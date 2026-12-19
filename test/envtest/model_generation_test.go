//go:build envtest

package envtest_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/inference/v1alpha1"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/controller"
)

func TestModelEditedDuringRejection(t *testing.T) {
	gate := &rejectionGate{
		rejecting: make(chan struct{}),
		edited:    make(chan struct{}),
	}
	c := startControlPlane(t, func(r *controller.Reconciler) {
		gate.Client = r.Client
		r.Client = gate
	})

	const namespace = "model-edit"
	maas := maasFixture{client: c}
	maas.existingPraxisTenant(t, namespace)
	awaitPraxisInstalled(t, c, namespace)
	provider := createProvider(t, c, namespace)
	model := externalModel(strings.Repeat("m", 64), namespace,
		withModelName("chat"), withProviderModel(provider.Name, "chat"))
	require.NoError(t, c.Create(t.Context(), model))

	// The long name is rejected after resolving the provider. Remove that
	// route before the API server replies to the first rejection patch.
	select {
	case <-gate.rejecting:
	case <-time.After(eventuallyTimeout):
		t.Fatal("controller did not report InvalidName")
	}
	base := model.DeepCopy()
	model.Spec.ExternalProviderRefs[0].Ref.Name = "missing"
	require.NoError(t, c.Patch(t.Context(), model, client.MergeFrom(base)))
	require.Greater(t, model.Generation, base.Generation)
	close(gate.edited)

	assert.EventuallyWithT(t, func(collect *assert.CollectT) {
		var current inferencev1alpha1.ExternalModel
		require.NoError(collect, c.Get(t.Context(), client.ObjectKeyFromObject(model), &current))
		require.Equal(collect, model.Generation, current.Status.ObservedGeneration)
		requireModelReason(collect, &current, "ProviderNotReady", model.Generation)
	}, eventuallyTimeout, pollInterval)

	// Polling alone could miss a stale second rejection. Check every
	// InvalidName response the API server returned during the edit.
	gate.mu.Lock()
	defer gate.mu.Unlock()
	require.NotEmpty(t, gate.reports)
	for _, report := range gate.reports {
		require.Equal(t, model.Generation, report.Generation)
		require.Equal(t, base.Generation, report.Status.ObservedGeneration, "InvalidName belongs to the original spec")
		for _, condition := range report.Status.Conditions {
			assert.Equal(t, base.Generation, condition.ObservedGeneration, condition.Type)
		}
	}
}

type rejectionGate struct {
	client.Client
	once              sync.Once
	rejecting, edited chan struct{}
	mu                sync.Mutex
	reports           []*inferencev1alpha1.ExternalModel
}

//nolint:ireturn // Match client.Client.Status.
func (g *rejectionGate) Status() client.SubResourceWriter {
	return &gatedStatusWriter{SubResourceWriter: g.Client.Status(), gate: g}
}

type gatedStatusWriter struct {
	client.SubResourceWriter
	gate *rejectionGate
}

func (w *gatedStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	model, ok := obj.(*inferencev1alpha1.ExternalModel)
	if !ok {
		return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
	}
	ready := apimeta.FindStatusCondition(model.Status.Conditions, "Ready")
	if ready == nil || ready.Reason != "InvalidName" {
		return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
	}
	g := w.gate
	g.once.Do(func() { close(g.rejecting) })
	select {
	case <-g.edited:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := w.SubResourceWriter.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	g.mu.Lock()
	g.reports = append(g.reports, model.DeepCopy())
	g.mu.Unlock()
	return nil
}
