/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package consumerportal

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

// ConsumerPortalProxyReadyCondition reports the health of the consumer portal auth
// proxy Deployment this controller deploys: True when the proxy is available,
// False with the pod-level failure detail (for example the x509 error that
// made it crash-loop) when it is not. It complements the AITenant's
// OIDCReady condition (owned by maas-controller), which reports issuer and
// configuration health: OIDCReady=True beside ConsumerPortalProxyReady=False means
// the issuer is fine but the proxy that fronts it is not.
//
// This condition is the one narrow exception to "ai-gateway-controller never
// writes AITenant": it is written here, on the status subresource only, and
// maas-controller must not write this condition type.
const ConsumerPortalProxyReadyCondition = "ConsumerPortalProxyReady"

// ReasonRoutesNotReady is the ConsumerPortalProxyReady reason while the proxy
// is healthy but the portal HTTPRoutes are not yet Accepted with resolved
// references.
const ReasonRoutesNotReady = "RoutesNotReady"

const routesNotReadyMessage = "consumer portal routes are not accepted by the Gateway yet"

// proxyUnavailableMessage is the detail-less failure message; a detailed one
// is proxyUnavailableMessage + ": " + detail.
const proxyUnavailableMessage = "consumer portal auth proxy is not available"

// maxProxyDetailLen caps the pod failure detail embedded in the condition
// message; the kubelet caps termination messages at a larger bound, so the
// condition stays readable regardless.
const maxProxyDetailLen = 200

// Credential redaction for captured error text. A Redis connection URL that
// fails to parse carries its userinfo into the proxy's error, nothing
// downstream redacts it, and FallbackToLogsOnError copies a byte-capped log
// tail whose first bytes can fall anywhere inside that URL. Three shapes are
// redacted, in this order:
//
//   - schemeUserinfoPattern: everything between "scheme://" and the last "@"
//     before the host (empty usernames, token-only userinfo and stray "@" in
//     a malformed password included);
//   - leadingUserinfoPattern: a tail that starts inside the userinfo, so the
//     first token runs straight into "@" with no "user:" prefix
//     ("S3cr3t@redis.example.com:6379/0");
//   - bareUserinfoPattern: "user:pass@" or ":pass@" whose scheme was split off
//     by truncation or line wrapping ("maas:pass@redis.example.com"), and a
//     password containing "/" that stops schemeUserinfoPattern.
//
// Over-redacting (an e-mail address at the start of a line, say) only costs
// diagnostic detail; under-redacting publishes a password in AITenant status.
var (
	schemeUserinfoPattern  = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s]*@`)
	leadingUserinfoPattern = regexp.MustCompile(`^\s*\S*[^\s@]@`)
	bareUserinfoPattern    = regexp.MustCompile(`[^/@:\s()]*:\S*[^\s@]@`)
)

// redactCredentials applies the userinfo redactions above. It runs on the
// raw text, before timestamps are stripped and before the length cap, so a
// cap can never leave a partial credential the patterns no longer match.
func redactCredentials(s string) string {
	s = leadingUserinfoPattern.ReplaceAllStringFunc(s, func(match string) string {
		if strings.Contains(match, "://") {
			// A complete URL: schemeUserinfoPattern redacts it and keeps
			// the scheme.
			return match
		}
		return "***@"
	})
	s = schemeUserinfoPattern.ReplaceAllString(s, "${1}***:***@")
	return bareUserinfoPattern.ReplaceAllStringFunc(s, func(match string) string {
		if i := strings.Index(match, "://"); i >= 0 {
			// A URL schemeUserinfoPattern could not handle (a "/" inside
			// the password) or already redacted: keep the scheme.
			return match[:i+len("://")] + "***:***@"
		}
		return "***:***@"
	})
}

// timestampPattern strips the timestamps proxy log lines start with: the
// termination message repeats on every container restart with a fresh
// timestamp, and a volatile message would rewrite the AITenant status on
// every resync and wake its watchers. Matches both ISO-8601
// (2026-11-19T18:34:57Z) and Go's log format (2026/11/19 05:28:38), which
// kube-auth-proxy uses.
var timestampPattern = regexp.MustCompile(`\[?\d{4}[-/]\d{2}[-/]\d{2}(?:[T ][\d:.]+(?:Z|[+-]\d{2}:?\d{2})?)?\]?`)

// proxyDeploymentHealth assesses the auth proxy Deployment and returns
// condition fields. status is a metav1.ConditionStatus string; message is
// deterministic for a given failure mode so repeated reconciles do not churn
// the AITenant status.
func (r *Reconciler) proxyDeploymentHealth(ctx context.Context, namespace string) (status, reason, message string, err error) {
	// List the pods first: they are the authority on what is actually
	// running, and reading the Deployment after them means its conditions
	// cannot be older than the pod state they are weighed against.
	pods, podErr := r.listProxyPods(ctx, namespace)
	if podErr != nil {
		// Without the pods the assessment cannot distinguish a stalled
		// rollout (old replica Available, replacement crash-looping) from a
		// healthy one, and a wrong verdict here would overwrite a correct
		// condition. Fail the assessment: the reconcile retries and the
		// existing condition stands until the pods can be read.
		return "", "", "", fmt.Errorf("list auth proxy pods in %s: %w", namespace, podErr)
	}

	deployment := &unstructured.Unstructured{}
	deployment.SetGroupVersionKind(gvkDeployment)
	// APIReader bypasses the informer cache for the same reason as
	// routesReady: the Deployment was applied moments earlier in this
	// reconcile, so a cached Get could still return the pre-apply object and
	// report a just-rolled proxy as missing. The extra API-server read on
	// each resync is the price of an accurate first report; the Deployment
	// watch keeps later reports timely.
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: AuthProxyName}, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return "False", "NotDeployed", "consumer portal auth proxy Deployment was not found", nil
		}
		return "", "", "", fmt.Errorf("get Deployment %s/%s: %w", namespace, AuthProxyName, err)
	}

	reason, detail := proxyPodsFailure(pods)
	if reason != "" {
		if detail != "" {
			return "False", reason, proxyUnavailableMessage + ": " + detail, nil
		}
		return "False", reason, proxyUnavailableMessage, nil
	}
	// An expired progress deadline is more specific than a generic pending
	// verdict: an unschedulable replacement pod reports no container failure,
	// so the deadline is the only signal that the rollout failed. Pod-level
	// failures above still take precedence.
	if prStatus, prReason, _ := deploymentCondition(deployment, "Progressing"); prStatus == "False" && prReason == "ProgressDeadlineExceeded" {
		return "False", prReason, proxyUnavailableMessage + ": the auth proxy rollout failed its progress deadline", nil
	}
	// Available requires the newest pod to be Ready: a stalled rolling update
	// keeps the old replica (and with it the Deployment's Available
	// condition) healthy long after the rollout gave up — through the
	// restart-window seconds each crash attempt spends between container
	// states, and through the Progressing condition's transition to
	// ProgressDeadlineExceeded once the deadline passes. The newest pod is
	// the rollout's verdict: ready when it completed, crash-looping or
	// pending when it did not.
	if len(pods) > 0 && !newestPodReady(pods) {
		return "False", "RolloutInProgress", proxyUnavailableMessage + ": the auth proxy rollout has not completed", nil
	}
	// An explicit spec.replicas: 0 leaves Kubernetes free to report
	// Available=True (zero replicas meet the minimum) while nothing can
	// serve; the empty pod list also skips the readiness check.
	if replicas, found, _ := unstructured.NestedInt64(deployment.Object, "spec", "replicas"); found && replicas == 0 {
		return "False", "ScaledToZero", proxyUnavailableMessage + ": the auth proxy is scaled to zero", nil
	}
	if deploymentConditionTrue(deployment, "Available") {
		// Available alone is not enough: right after a template update the
		// Deployment still reports the previous rollout's Available=True,
		// and the only pod listed may be the old template's Ready pod (the
		// replacement not created yet, or blocked by quota). Report
		// Available only once the rollout of the current template is
		// complete.
		if !rolloutComplete(deployment) {
			return "False", "RolloutInProgress", proxyUnavailableMessage + ": the auth proxy rollout has not completed", nil
		}
		return "True", "Available", "consumer portal auth proxy is available", nil
	}

	// The Deployment's own Progressing condition carries signal the pods
	// cannot (yet) provide, e.g. during the first rollout window before any
	// pod has failed; its message is deterministic for a given rollout state.
	_, prReason, prMessage := deploymentCondition(deployment, "Progressing")
	if prReason != "" {
		reason = prReason
	} else {
		reason = "NotAvailable"
	}
	if prMessage != "" {
		detail = sanitizeProxyDetail(prMessage)
	}
	if detail != "" {
		return "False", reason, proxyUnavailableMessage + ": " + detail, nil
	}
	return "False", reason, proxyUnavailableMessage, nil
}

// listProxyPods lists the auth proxy pods by their conventional label.
func (r *Reconciler) listProxyPods(ctx context.Context, namespace string) ([]*corev1.Pod, error) {
	podList := &corev1.PodList{}
	if err := r.APIReader.List(ctx, podList,
		client.InNamespace(namespace),
		client.MatchingLabels{"app.kubernetes.io/name": AuthProxyName},
	); err != nil {
		return nil, err
	}
	pods := make([]*corev1.Pod, 0, len(podList.Items))
	for i := range podList.Items {
		pods = append(pods, &podList.Items[i])
	}
	return pods, nil
}

// proxyPodsFailure reports the failure of the newest failing pod: with
// terminationMessagePolicy: FallbackToLogsOnError the kubelet copies the
// container's last log line (for example the x509 error) into
// status.containerStatuses[].lastState.terminated.message, and crash-looping
// containers surface state.waiting.reason instead. Keyed to the newest pod so
// the report is deterministic regardless of list order.
func proxyPodsFailure(pods []*corev1.Pod) (reason, detail string) {
	var newestFailure time.Time
	for _, pod := range pods {
		if !pod.GetDeletionTimestamp().IsZero() {
			// A deleting pod's lingering failure must not mask the Ready
			// replacement that is already serving.
			continue
		}
		created := pod.GetCreationTimestamp().Time
		if !newestFailure.IsZero() && !created.After(newestFailure) {
			continue
		}
		podReason, podDetail := proxyContainerFailure(pod)
		if podReason == "" {
			continue
		}
		newestFailure = created
		reason, detail = podReason, podDetail
	}
	return reason, detail
}

// newestPodReady reports whether the most recently created proxy pod passes
// its readiness probe: the rollout's verdict on the current template.
func newestPodReady(pods []*corev1.Pod) bool {
	var newest *corev1.Pod
	for _, pod := range pods {
		if !pod.GetDeletionTimestamp().IsZero() {
			continue
		}
		if newest == nil || pod.GetCreationTimestamp().After(newest.GetCreationTimestamp().Time) {
			newest = pod
		}
	}
	return newest != nil && podReady(newest)
}

// proxyContainerFailure extracts the current failure of a proxy pod's
// container: the crash-loop termination message when the container is in
// back-off, or the waiting reason (image pull, config errors) otherwise.
// Recovery is judged by pod readiness, not container state: a crash-looping
// container briefly runs during every restart attempt, and treating that as
// recovered would let an old replica's availability mask the stalled rollout
// for the seconds each assessment lands in that window.
func proxyContainerFailure(pod *corev1.Pod) (reason, detail string) {
	if pod.Status.Phase == corev1.PodRunning && podReady(pod) {
		return "", ""
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if waiting := cs.State.Waiting; waiting != nil {
			if waiting.Reason == "PodInitializing" || waiting.Reason == "ContainerCreating" {
				continue
			}
			// Image and config failures (ImagePullBackOff,
			// CreateContainerConfigError, ...) describe the current problem;
			// a lingering termination message describes an earlier, different
			// one and must not mask them.
			if waiting.Reason != "" && waiting.Reason != "CrashLoopBackOff" {
				return waiting.Reason, sanitizeProxyDetail(waiting.Message)
			}
			if terminated := cs.LastTerminationState.Terminated; terminated != nil && terminated.Message != "" {
				return "CrashLoopBackOff", sanitizeProxyDetail(terminated.Message)
			}
			if waiting.Reason == "CrashLoopBackOff" {
				// The kubelet intermittently fails to capture the termination
				// message; the back-off timing in waiting.Message is noise, not
				// failure detail. Report the reason without detail and let the
				// no-downgrade rule keep the previously captured detail.
				return waiting.Reason, ""
			}
		}
		// Not waiting (running or terminated) and the pod is not ready: a
		// lingering termination from the crash the container has not
		// recovered from — the pod would be ready otherwise — still counts.
		// The reason is reported even when the message is empty, so the
		// no-downgrade rule (keyed on reason) keeps previously captured
		// detail instead of the assessment degrading to a rollout-in-progress
		// report.
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			return "CrashLoopBackOff", sanitizeProxyDetail(cs.State.Terminated.Message)
		}
		if cs.State.Running != nil && !podReady(pod) {
			if terminated := cs.LastTerminationState.Terminated; terminated != nil {
				return "CrashLoopBackOff", sanitizeProxyDetail(terminated.Message)
			}
		}
	}
	return "", ""
}

// podReady reports whether every container of the pod passes its readiness
// probe.
func podReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// sanitizeProxyDetail strips timestamps and collapses whitespace so the
// condition message is stable across container restarts, and caps its length
// on a rune boundary so the message never carries invalid UTF-8.
func sanitizeProxyDetail(s string) string {
	s = redactCredentials(s)
	s = timestampPattern.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(lastErrorLine(s)), " ")
	// Keep the tail, not the head: oauth2-proxy wraps the root cause last
	// ("... error building OIDC ProviderVerifier: ...: x509: certificate
	// signed by unknown authority"), so a head cap would drop exactly the
	// part an admin needs.
	if runes := []rune(s); len(runes) > maxProxyDetailLen {
		s = "…" + string(runes[len(runes)-(maxProxyDetailLen-1):])
	}
	return s
}

// lastErrorLine returns the last line of a captured log tail that mentions an
// error, or the last non-empty line when none does: the termination message
// carries several log lines ("Performing OIDC Discovery..." before the fatal
// one), and only the fatal line explains the failure.
func lastErrorLine(s string) string {
	lines := strings.Split(s, "\n")
	last := ""
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if last == "" {
			last = line
		}
		if strings.Contains(strings.ToLower(line), "error") {
			return line
		}
	}
	return last
}

// detailIsClean reports whether previously published detail survives the
// current redaction unchanged.
func detailIsClean(detail string) bool {
	return redactCredentials(detail) == detail
}

// reconcileProxyCondition assesses the proxy and upserts the
// ConsumerPortalProxyReady condition on the AITenant.
func (r *Reconciler) reconcileProxyCondition(ctx context.Context, aitenant *unstructured.Unstructured, infraNamespace string,
	mode Mode, routesReady bool) error {
	status, reason, message, err := r.proxyDeploymentHealth(ctx, infraNamespace)
	if err != nil {
		return err
	}
	// A healthy proxy behind routes the Gateway has not accepted yet serves
	// no one: report that instead of Available, so the condition, not the
	// presence of status.consumerPortal, is the portal's readiness signal.
	if status == conditionTrue && !routesReady {
		status, reason, message = conditionFalse, ReasonRoutesNotReady, routesNotReadyMessage
	}
	// Name the sign-in mode so an admin can tell OIDC from OpenShift sign-in
	// without reading the proxy arguments.
	message = withSignInMode(message, mode)
	// observedGeneration identifies the generation whose resources the
	// assessment was based on: the reconciliation's AITenant snapshot, not
	// whatever generation is live by the time the condition is published.
	generation, _, _ := unstructured.NestedInt64(aitenant.Object, "metadata", "generation")
	return r.setProxyCondition(ctx, aitenant, status, reason, message, generation)
}

// setProxyCondition upserts the ConsumerPortalProxyReady condition on the AITenant
// status subresource. It only writes when the condition content actually
// changed, so a steady state does not wake AITenant watchers on every resync.
func (r *Reconciler) setProxyCondition(ctx context.Context, aitenant *unstructured.Unstructured, status, reason, message string, observedGeneration int64) error {
	return retry.OnError(retry.DefaultBackoff, apierrors.IsConflict, func() error {
		live := tenant.NewAITenant()
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(aitenant), live); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("get AITenant %s: %w", client.ObjectKeyFromObject(aitenant), err)
		}
		if live.GetUID() != aitenant.GetUID() {
			// The AITenant was deleted and recreated at the same key between
			// the assessment and this write: publishing would stamp a verdict
			// for the old incarnation onto the new object.
			return nil
		}
		liveGeneration, _, _ := unstructured.NestedInt64(live.Object, "metadata", "generation")
		if liveGeneration != observedGeneration {
			// The AITenant changed since the snapshot this assessment is
			// based on: publishing it would stamp a stale verdict onto a
			// newer generation. The generation change already triggered a
			// re-reconcile, which will publish a fresh assessment.
			return nil
		}
		conditions, _, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
		// NestedSlice returns a deep copy, but upsertProxyCondition replaces
		// elements of that copy in place; keep the pre-upsert elements for
		// the merge-patch base so the patch carries exactly the change.
		original := make([]any, len(conditions))
		copy(original, conditions)
		next, changed := upsertProxyCondition(conditions, map[string]any{
			"type":               ConsumerPortalProxyReadyCondition,
			"status":             status,
			"reason":             reason,
			"message":            message,
			"observedGeneration": observedGeneration,
		})
		if !changed {
			return nil
		}
		if err := unstructured.SetNestedSlice(live.Object, next, "status", "conditions"); err != nil {
			return err
		}
		// Optimistic lock: without the resourceVersion precondition a merge
		// patch never conflicts, and a concurrent foreign-condition write
		// (e.g. maas-controller's OIDCReady) between the read and this patch
		// would be silently reverted. With it, the conflict triggers the
		// retry above with a fresh read.
		if err := r.Client.Status().Patch(ctx, live, client.MergeFromWithOptions(
			aitenantDeepCopyWithConditions(live, original), client.MergeFromWithOptimisticLock{})); err != nil {
			r.Log.Info("auth proxy condition patch failed", "detail", err)
			return err
		}
		return nil
	})
}

// removeProxyCondition removes the ConsumerPortalProxyReady condition, used when the
// proxy is torn down so the AITenant does not carry a stale report.
func (r *Reconciler) removeProxyCondition(ctx context.Context, aitenant *unstructured.Unstructured) error {
	if aitenant == nil {
		return nil
	}
	return retry.OnError(retry.DefaultBackoff, apierrors.IsConflict, func() error {
		live := tenant.NewAITenant()
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(aitenant), live); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("get AITenant %s: %w", client.ObjectKeyFromObject(aitenant), err)
		}
		if live.GetUID() != aitenant.GetUID() {
			// The AITenant was deleted and recreated at the same key: the
			// replacement's condition belongs to its own incarnation.
			return nil
		}
		conditions, _, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
		kept := make([]any, 0, len(conditions))
		removed := false
		for _, condition := range conditions {
			if cm, ok := condition.(map[string]any); ok && cm["type"] == ConsumerPortalProxyReadyCondition {
				removed = true
				continue
			}
			kept = append(kept, condition)
		}
		if !removed {
			return nil
		}
		if err := unstructured.SetNestedSlice(live.Object, kept, "status", "conditions"); err != nil {
			return err
		}
		return r.Client.Status().Patch(ctx, live, client.MergeFromWithOptions(
			aitenantDeepCopyWithConditions(live, conditions), client.MergeFromWithOptimisticLock{}))
	})
}

// aitenantDeepCopyWithConditions returns a deep copy of live with the
// pre-mutation conditions restored, so MergeFrom produces a patch containing
// only the conditions change.
func aitenantDeepCopyWithConditions(live *unstructured.Unstructured, conditions []any) *unstructured.Unstructured {
	base := live.DeepCopy()
	_ = unstructured.SetNestedSlice(base.Object, conditions, "status", "conditions")
	return base
}

// upsertProxyCondition inserts or replaces the ConsumerPortalProxyReady condition in
// the conditions slice and reports whether anything changed. LastTransitionTime
// is preserved on update and set on insert.
func upsertProxyCondition(conditions []any, condition map[string]any) ([]any, bool) {
	now := time.Now().UTC().Format(time.RFC3339)
	condition = copyConditionMap(condition)
	changed := false
	for i, existing := range conditions {
		em, ok := existing.(map[string]any)
		if !ok || em["type"] != ConsumerPortalProxyReadyCondition {
			continue
		}
		condition["lastTransitionTime"] = em["lastTransitionTime"]
		if em["status"] != condition["status"] {
			condition["lastTransitionTime"] = now
		}
		// observedGeneration is compared numerically: the live condition
		// decodes it as float64 while the freshly built one carries an int64,
		// and comparing the two as interfaces would never be equal.
		contentChanged := em["reason"] != condition["reason"] || em["message"] != condition["message"] ||
			em["status"] != condition["status"] ||
			conditionNumber(em["observedGeneration"]) != conditionNumber(condition["observedGeneration"])
		// No-downgrade rule: for the same status and reason, a detail-less
		// assessment must not erase previously captured failure detail (the
		// kubelet captures the termination message only intermittently, so
		// assessments alternate between detailed and detail-less).
		// The kept detail must also pass the current redaction: a message
		// published before a redaction fix must not be preserved forever.
		// Both messages may carry the sign-in mode suffix; compare without it,
		// and only keep the old detail when the mode is the same.
		existingMessage, _ := em["message"].(string)
		newMessage, _ := condition["message"].(string)
		existingBase, existingMode := splitSignInMode(existingMessage)
		newBase, newSuffixMode := splitSignInMode(newMessage)
		// Messages written before the mode suffix existed were all OIDC: the
		// first reconcile after an upgrade must keep their captured detail.
		newMode := newSuffixMode
		if existingMode == "" {
			existingMode = ModeOIDC
		}
		if newMode == "" {
			newMode = ModeOIDC
		}
		sameGeneration := conditionNumber(em["observedGeneration"]) == conditionNumber(condition["observedGeneration"])
		if contentChanged && em["reason"] == condition["reason"] && em["status"] == condition["status"] && sameGeneration &&
			existingMode == newMode &&
			newBase == proxyUnavailableMessage && strings.HasPrefix(existingBase, proxyUnavailableMessage+": ") &&
			detailIsClean(strings.TrimPrefix(existingBase, proxyUnavailableMessage+": ")) {
			// Status, reason and generation are equal: keep the captured
			// detail, in the new message's suffix form (a legacy unsuffixed
			// message gains the mode once, then stays stable).
			condition["message"] = withSignInMode(existingBase, newSuffixMode)
			contentChanged = condition["message"] != em["message"]
		}
		if contentChanged {
			conditions[i] = condition
			changed = true
		}
		return conditions, changed
	}
	condition["lastTransitionTime"] = now
	return append(conditions, condition), true
}

// signInModeSuffix wraps the sign-in mode appended to condition messages.
const signInModeSuffixStart, signInModeSuffixEnd = " (sign-in: ", ")"

// withSignInMode appends the sign-in mode to a condition message.
func withSignInMode(message string, mode Mode) string {
	if mode == "" {
		return message
	}
	return message + signInModeSuffixStart + string(mode) + signInModeSuffixEnd
}

// splitSignInMode separates a trailing sign-in mode suffix from a condition
// message; messages without one return an empty mode.
func splitSignInMode(message string) (base string, mode Mode) {
	for _, m := range []Mode{ModeOIDC, ModeOpenShift} {
		if suffix := signInModeSuffixStart + string(m) + signInModeSuffixEnd; strings.HasSuffix(message, suffix) {
			return strings.TrimSuffix(message, suffix), m
		}
	}
	return message, ""
}

// conditionNumber normalizes a condition's numeric field for comparison
// across JSON-decoded (float64) and freshly built (int64) values.
func conditionNumber(v any) float64 {
	switch n := v.(type) {
	case int64:
		return float64(n)
	case float64:
		return n
	default:
		return -1
	}
}

func copyConditionMap(condition map[string]any) map[string]any {
	out := make(map[string]any, len(condition))
	for k, v := range condition {
		out[k] = v
	}
	return out
}

// rolloutComplete reports whether the Deployment's current template has
// fully rolled out, with the same checks as `kubectl rollout status`: the
// deployment controller observed the latest generation, every desired
// replica runs the current template, no old replica is left, and every
// updated replica is available.
func rolloutComplete(deployment *unstructured.Unstructured) bool {
	generation := deployment.GetGeneration()
	observed, _, _ := unstructured.NestedInt64(deployment.Object, "status", "observedGeneration")
	if observed < generation {
		return false
	}
	desired, found, _ := unstructured.NestedInt64(deployment.Object, "spec", "replicas")
	if !found {
		desired = 1 // the API server default
	}
	updated, _, _ := unstructured.NestedInt64(deployment.Object, "status", "updatedReplicas")
	replicas, _, _ := unstructured.NestedInt64(deployment.Object, "status", "replicas")
	available, _, _ := unstructured.NestedInt64(deployment.Object, "status", "availableReplicas")
	return updated >= desired && replicas <= updated && available >= updated
}

func deploymentConditionTrue(deployment *unstructured.Unstructured, conditionType string) bool {
	status, _, _ := deploymentCondition(deployment, conditionType)
	return status == "True"
}

func deploymentCondition(deployment *unstructured.Unstructured, conditionType string) (status, reason, message string) {
	conditions, _, _ := unstructured.NestedSlice(deployment.Object, "status", "conditions")
	for _, condition := range conditions {
		cm, ok := condition.(map[string]any)
		if !ok || cm["type"] != conditionType {
			continue
		}
		s, _ := cm["status"].(string)
		r, _ := cm["reason"].(string)
		m, _ := cm["message"].(string)
		return s, r, m
	}
	return "", "", ""
}

// maasTenantConfigForProxyDeployment maps the auth proxy Deployment's status
// changes to the MaasTenantConfigs whose infrastructure namespace contains
// it, so a crash loop or recovery re-reconciles the portal immediately
// instead of waiting for the resync interval.
func (r *Reconciler) maasTenantConfigForProxyDeployment(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetName() != AuthProxyName {
		return nil
	}
	return r.maasTenantConfigsForInfraNamespace(ctx, obj.GetNamespace())
}

// maasTenantConfigForProxyPod maps the auth proxy pods' status transitions
// (crash-loop restarts, back-off, recovery) to the MaasTenantConfigs whose
// infrastructure namespace contains them.
func (r *Reconciler) maasTenantConfigForProxyPod(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.maasTenantConfigsForInfraNamespace(ctx, obj.GetNamespace())
}

// maasTenantConfigsForInfraNamespace lists the MaasTenantConfigs whose
// infrastructure namespace is namespace.
func (r *Reconciler) maasTenantConfigsForInfraNamespace(ctx context.Context, namespace string) []reconcile.Request {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(tenant.MaasTenantConfigGVK.GroupVersion().WithKind(tenant.MaasTenantConfigGVK.Kind + "List"))
	if err := r.Client.List(ctx, list); err != nil {
		return nil
	}
	requests := []reconcile.Request{}
	for i := range list.Items {
		if InfraNamespace(&list.Items[i]) == namespace {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: list.Items[i].GetNamespace(),
				Name:      list.Items[i].GetName(),
			}})
		}
	}
	return requests
}
