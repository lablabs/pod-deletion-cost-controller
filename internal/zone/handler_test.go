package zone_test

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/lablabs/pod-deletion-cost-controller/internal/controller"
	"github.com/lablabs/pod-deletion-cost-controller/internal/zone"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

const (
	namespace = "default"
	rsUID     = types.UID("rs-uid-1")
)

func node(name, zoneName string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   name,
		Labels: map[string]string{zone.TopologyZoneAnnotation: zoneName},
	}}
}

func readyPod(name, nodeName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID("uid-" + name),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "ReplicaSet",
				Name:       "test-rs",
				UID:        rsUID,
			}},
		},
		Spec: corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

func deployment() *appv1.Deployment {
	return &appv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:        "test-deployment",
		Namespace:   namespace,
		Annotations: map[string]string{controller.EnableAnnotation: "true"},
	}}
}

func newClient(t *testing.T, staleList bool, objs ...crclient.Object) crclient.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appv1.AddToScheme(scheme))
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithIndex(&corev1.Pod{}, controller.PodToRSIndex, func(obj crclient.Object) []string {
			for _, owner := range obj.(*corev1.Pod).OwnerReferences {
				if owner.Kind == "ReplicaSet" {
					return []string{string(owner.UID)}
				}
			}
			return nil
		}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c crclient.WithWatch, list crclient.ObjectList, opts ...crclient.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				if podList, ok := list.(*corev1.PodList); ok && staleList {
					for i := range podList.Items {
						delete(podList.Items[i].Annotations, controller.PodDeletionCostAnnotation)
					}
				}
				return nil
			},
		}).
		Build()
}

func costOf(t *testing.T, c crclient.Client, name string) int {
	t.Helper()
	p := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, p))
	cost, ok := controller.GetPodDeletionCost(p)
	require.True(t, ok, "pod %s has no deletion cost", name)
	return cost
}

func TestHandler_Handle_RepeatedReconcileKeepsTheSameCost(t *testing.T) {
	for _, staleList := range []bool{false, true} {
		t.Run(fmt.Sprintf("staleList=%v", staleList), func(t *testing.T) {
			first, second := readyPod("first", "node-a"), readyPod("second", "node-a")
			c := newClient(t, staleList, node("node-a", "zone-a"), first, second)
			h := zone.NewHandler(c)
			log := zap.New()

			require.NoError(t, h.Handle(context.Background(), log, first.DeepCopy(), deployment()))
			require.NoError(t, h.Handle(context.Background(), log, first.DeepCopy(), deployment()))
			require.NoError(t, h.Handle(context.Background(), log, second.DeepCopy(), deployment()))

			assert.Equal(t, math.MaxInt32, costOf(t, c, "first"))
			assert.Equal(t, math.MaxInt32-1, costOf(t, c, "second"))
		})
	}
}

func TestHandler_Handle_RepeatedReconcileDoesNotMoveAfterSiblingIsDeleted(t *testing.T) {
	for _, staleList := range []bool{false, true} {
		t.Run(fmt.Sprintf("staleList=%v", staleList), func(t *testing.T) {
			a1, a2 := readyPod("a1", "node-a"), readyPod("a2", "node-a")
			c := newClient(t, staleList, node("node-a", "zone-a"), a1, a2)
			h := zone.NewHandler(c)
			log := zap.New()

			require.NoError(t, h.Handle(context.Background(), log, a1.DeepCopy(), deployment()))
			require.NoError(t, h.Handle(context.Background(), log, a2.DeepCopy(), deployment()))
			require.NoError(t, c.Delete(context.Background(), a1.DeepCopy()))
			require.NoError(t, h.Handle(context.Background(), log, a2.DeepCopy(), deployment()))

			assert.Equal(t, math.MaxInt32-1, costOf(t, c, "a2"))
		})
	}
}

func TestHandler_Handle_PodDoesNotCompeteWithItsOwnCost(t *testing.T) {
	stored := readyPod("first", "node-a")
	controller.ApplyPodDeletionCost(stored, math.MaxInt32)
	c := newClient(t, false, node("node-a", "zone-a"), stored)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), readyPod("first", "node-a"), deployment()))

	assert.Equal(t, math.MaxInt32, costOf(t, c, "first"))
}

func TestHandler_Handle_EachZoneGetsItsOwnTopSlot(t *testing.T) {
	a1, a2, b1 := readyPod("a1", "node-a"), readyPod("a2", "node-a"), readyPod("b1", "node-b")
	c := newClient(t, false, node("node-a", "zone-a"), node("node-b", "zone-b"), a1, a2, b1)
	h := zone.NewHandler(c)

	for _, p := range []*corev1.Pod{a1, a2, b1} {
		require.NoError(t, h.Handle(context.Background(), zap.New(), p.DeepCopy(), deployment()))
	}

	assert.Equal(t, math.MaxInt32, costOf(t, c, "a1"))
	assert.Equal(t, math.MaxInt32-1, costOf(t, c, "a2"))
	assert.Equal(t, math.MaxInt32, costOf(t, c, "b1"))
}
