package zone_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/lablabs/pod-deletion-cost-controller/internal/controller"
	"github.com/lablabs/pod-deletion-cost-controller/internal/zone"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	return newCountingClient(t, staleList, nil, objs...)
}

// beforePatch is a pod as a lagging informer still shows it after a patch.
type beforePatch struct {
	cost, resourceVersion, patchedResourceVersion string
	hasCost                                       bool
}

// newCountingClient counts patches. With staleList, List shows a patched pod as it
// was before the patch until anything else changes it, like an informer that lags.
func newCountingClient(t *testing.T, staleList bool, patches *int, objs ...crclient.Object) crclient.Client {
	t.Helper()
	lagging := map[types.UID]beforePatch{}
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
				podList, ok := list.(*corev1.PodList)
				if !ok {
					return nil
				}
				for i := range podList.Items {
					p := &podList.Items[i]
					old, ok := lagging[p.UID]
					if !ok || p.ResourceVersion != old.patchedResourceVersion {
						continue
					}
					p.ResourceVersion = old.resourceVersion
					delete(p.Annotations, controller.PodDeletionCostAnnotation)
					if old.hasCost {
						p.Annotations[controller.PodDeletionCostAnnotation] = old.cost
					}
				}
				return nil
			},
			Patch: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, patch crclient.Patch, opts ...crclient.PatchOption) error {
				if patches != nil {
					*patches++
				}
				current := &corev1.Pod{}
				if err := c.Get(ctx, crclient.ObjectKeyFromObject(obj), current); err != nil {
					return err
				}
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if staleList {
					old := lagging[current.UID]
					if _, ok := lagging[current.UID]; !ok || current.ResourceVersion != old.patchedResourceVersion {
						old.cost, old.hasCost = current.Annotations[controller.PodDeletionCostAnnotation]
						old.resourceVersion = current.ResourceVersion
					}
					old.patchedResourceVersion = obj.GetResourceVersion()
					lagging[current.UID] = old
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

func TestHandler_Handle_SiblingMovesUpAfterTopPodIsDeleted(t *testing.T) {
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

			assert.Equal(t, math.MaxInt32, costOf(t, c, "a2"))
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

func rankedPod(name, nodeName string, cost int, created time.Time) *corev1.Pod {
	p := readyPod(name, nodeName)
	p.CreationTimestamp = metav1.NewTime(created)
	controller.ApplyPodDeletionCost(p, cost)
	return p
}

func terminating(p *corev1.Pod) *corev1.Pod {
	now := metav1.Now()
	p.DeletionTimestamp = &now
	p.Finalizers = []string{"test/hold"}
	return p
}

func markTerminating(t *testing.T, c crclient.Client, name string) *corev1.Pod {
	t.Helper()
	p := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, p))
	p.Finalizers = []string{"test/hold"}
	require.NoError(t, c.Update(context.Background(), p))
	require.NoError(t, c.Delete(context.Background(), p))
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, p))
	require.NotNil(t, p.DeletionTimestamp)
	return p
}

func TestHandler_Handle_LastPodFillsTheSlotsLeftByDeletedPods(t *testing.T) {
	for _, staleList := range []bool{false, true} {
		t.Run(fmt.Sprintf("staleList=%v", staleList), func(t *testing.T) {
			pods := []*corev1.Pod{readyPod("a1", "node-a"), readyPod("a2", "node-a"), readyPod("a3", "node-a"), readyPod("a4", "node-a")}
			c := newClient(t, staleList, node("node-a", "zone-a"), pods[0], pods[1], pods[2], pods[3])
			h := zone.NewHandler(c)
			log := zap.New()
			for _, p := range pods {
				require.NoError(t, h.Handle(context.Background(), log, p.DeepCopy(), deployment()))
			}

			require.NoError(t, c.Delete(context.Background(), pods[0].DeepCopy()))
			require.NoError(t, c.Delete(context.Background(), pods[2].DeepCopy()))
			require.NoError(t, h.Handle(context.Background(), log, pods[3].DeepCopy(), deployment()))

			assert.Equal(t, math.MaxInt32-1, costOf(t, c, "a2"))
			assert.Equal(t, math.MaxInt32, costOf(t, c, "a4"))
		})
	}
}

func TestHandler_Handle_TopPodLeavingALargeZoneCostsOnePatch(t *testing.T) {
	now := time.Now()
	objs := []crclient.Object{node("node-a", "zone-a")}
	for i := 0; i < 100; i++ {
		objs = append(objs, rankedPod(fmt.Sprintf("a%03d", i), "node-a", math.MaxInt32-i, now))
	}
	patches := 0
	c := newCountingClient(t, false, &patches, objs...)
	h := zone.NewHandler(c)

	top := markTerminating(t, c, "a000")
	require.NoError(t, h.Handle(context.Background(), zap.New(), top, deployment()))

	assert.Equal(t, 1, patches)
	assert.Equal(t, math.MaxInt32, costOf(t, c, "a099"))
	assert.Equal(t, math.MaxInt32-1, costOf(t, c, "a001"))
}

func TestHandler_Handle_TerminatingPodDoesNotHoldASlot(t *testing.T) {
	old := terminating(rankedPod("old", "node-a", math.MaxInt32, time.Now().Add(-time.Hour)))
	replacement := readyPod("replacement", "node-a")
	c := newClient(t, false, node("node-a", "zone-a"), old, replacement)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), replacement.DeepCopy(), deployment()))

	assert.Equal(t, math.MaxInt32, costOf(t, c, "replacement"))
}

func TestHandler_Handle_FinishedPodDoesNotHoldASlot(t *testing.T) {
	evicted := rankedPod("evicted", "node-a", math.MaxInt32, time.Now().Add(-time.Hour))
	evicted.Status.Phase = corev1.PodFailed
	replacement := readyPod("replacement", "node-a")
	c := newClient(t, false, node("node-a", "zone-a"), evicted, replacement)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), replacement.DeepCopy(), deployment()))

	assert.Equal(t, math.MaxInt32, costOf(t, c, "replacement"))
	assert.Equal(t, math.MaxInt32, costOf(t, c, "evicted"), "a finished pod is not patched")
}

func TestHandler_Handle_RepairsALonePodLeftBelowTheTopSlot(t *testing.T) {
	stale := rankedPod("stale", "node-a", math.MaxInt32-1, time.Now())
	c := newClient(t, false, node("node-a", "zone-a"), stale)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), stale.DeepCopy(), deployment()))

	assert.Equal(t, math.MaxInt32, costOf(t, c, "stale"))
}

func TestHandler_Handle_PodsOutsideTheRangeFillTheFreeSlots(t *testing.T) {
	now := time.Now()
	top := rankedPod("top", "node-a", math.MaxInt32-1, now)
	third := rankedPod("third", "node-a", math.MaxInt32-3, now)
	low := rankedPod("low", "node-a", math.MaxInt32-5, now)
	bottom := rankedPod("bottom", "node-a", math.MaxInt32-7, now)
	patches := 0
	c := newCountingClient(t, false, &patches, node("node-a", "zone-a"), top, third, low, bottom)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), top.DeepCopy(), deployment()))

	assert.Equal(t, 2, patches)
	assert.Equal(t, math.MaxInt32-1, costOf(t, c, "top"))
	assert.Equal(t, math.MaxInt32-3, costOf(t, c, "third"))
	assert.Equal(t, math.MaxInt32, costOf(t, c, "low"))
	assert.Equal(t, math.MaxInt32-2, costOf(t, c, "bottom"))
}

func TestHandler_Handle_DuplicateCostsAreSplit(t *testing.T) {
	now := time.Now()
	a := rankedPod("a", "node-a", math.MaxInt32, now)
	b := rankedPod("b", "node-a", math.MaxInt32, now)
	c := newClient(t, false, node("node-a", "zone-a"), a, b)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), a.DeepCopy(), deployment()))

	assert.ElementsMatch(t, []int{math.MaxInt32, math.MaxInt32 - 1}, []int{costOf(t, c, "a"), costOf(t, c, "b")})
}

func TestHandler_Handle_CompactZoneIssuesNoWrites(t *testing.T) {
	now := time.Now()
	a1 := rankedPod("a1", "node-a", math.MaxInt32, now)
	a2 := rankedPod("a2", "node-a", math.MaxInt32-1, now)
	b1 := rankedPod("b1", "node-b", math.MaxInt32, now)
	patches := 0
	c := newCountingClient(t, false, &patches, node("node-a", "zone-a"), node("node-b", "zone-b"), a1, a2, b1)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), a2.DeepCopy(), deployment()))

	assert.Zero(t, patches)
}

func TestHandler_Handle_PodsWithoutALiveNodeAreSkipped(t *testing.T) {
	pending := rankedPod("pending", "", math.MaxInt32-4, time.Now())
	pending.Status.Phase = corev1.PodPending
	orphan := rankedPod("orphan", "gone-node", math.MaxInt32-4, time.Now().Add(-time.Hour))
	a1 := readyPod("a1", "node-a")
	patches := 0
	c := newCountingClient(t, false, &patches, node("node-a", "zone-a"), pending, orphan, a1)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), a1.DeepCopy(), deployment()))

	assert.Equal(t, 1, patches)
	assert.Equal(t, math.MaxInt32, costOf(t, c, "a1"))
	assert.Equal(t, math.MaxInt32-4, costOf(t, c, "pending"))
	assert.Equal(t, math.MaxInt32-4, costOf(t, c, "orphan"))
}

func TestHandler_Handle_UsesTheSpreadByLabel(t *testing.T) {
	rackNode := func(name, rack string) *corev1.Node {
		n := node(name, "zone-a")
		n.Labels["rack"] = rack
		return n
	}
	dep := deployment()
	dep.Annotations[zone.SpreadByAnnotation] = "rack"
	r1, r2 := readyPod("r1", "node-1"), readyPod("r2", "node-2")
	c := newClient(t, false, rackNode("node-1", "rack-1"), rackNode("node-2", "rack-2"), r1, r2)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), r1.DeepCopy(), dep))
	require.NoError(t, h.Handle(context.Background(), zap.New(), r2.DeepCopy(), dep))

	assert.Equal(t, math.MaxInt32, costOf(t, c, "r1"))
	assert.Equal(t, math.MaxInt32, costOf(t, c, "r2"))
}

func patchFailingClient(t *testing.T, failOn string, failure error, objs ...crclient.Object) crclient.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithIndex(&corev1.Pod{}, controller.PodToRSIndex, func(crclient.Object) []string { return []string{string(rsUID)} }).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, patch crclient.Patch, opts ...crclient.PatchOption) error {
				if obj.GetName() == failOn {
					return failure
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
}

func TestHandler_Handle_PodGoneDuringPatchIsSkipped(t *testing.T) {
	gone := rankedPod("gone", "node-a", math.MaxInt32-1, time.Now())
	c := patchFailingClient(t, "gone", apierrors.NewNotFound(corev1.Resource("pods"), "gone"), node("node-a", "zone-a"), gone)
	h := zone.NewHandler(c)

	assert.NoError(t, h.Handle(context.Background(), zap.New(), gone.DeepCopy(), deployment()))
}

func TestHandler_Handle_PatchFailureDoesNotBlockTheOtherPods(t *testing.T) {
	now := time.Now()
	stuck := rankedPod("stuck", "node-a", math.MaxInt32-2, now)
	a2 := rankedPod("a2", "node-a", math.MaxInt32-3, now)
	b1 := rankedPod("b1", "node-b", math.MaxInt32-1, now)
	c := patchFailingClient(t, "stuck", apierrors.NewForbidden(corev1.Resource("pods"), "stuck", errors.New("denied")),
		node("node-a", "zone-a"), node("node-b", "zone-b"), stuck, a2, b1)
	h := zone.NewHandler(c)

	err := h.Handle(context.Background(), zap.New(), b1.DeepCopy(), deployment())

	assert.Error(t, err)
	assert.Equal(t, math.MaxInt32-1, costOf(t, c, "a2"))
	assert.Equal(t, math.MaxInt32, costOf(t, c, "b1"))
}

func TestHandler_Handle_FailedPatchIsRetried(t *testing.T) {
	stale := rankedPod("stale", "node-a", math.MaxInt32-1, time.Now())
	fail := true
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node("node-a", "zone-a"), stale).
		WithIndex(&corev1.Pod{}, controller.PodToRSIndex, func(crclient.Object) []string { return []string{string(rsUID)} }).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, patch crclient.Patch, opts ...crclient.PatchOption) error {
				if fail {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	h := zone.NewHandler(c)

	require.Error(t, h.Handle(context.Background(), zap.New(), stale.DeepCopy(), deployment()))
	fail = false
	require.NoError(t, h.Handle(context.Background(), zap.New(), stale.DeepCopy(), deployment()))

	assert.Equal(t, math.MaxInt32, costOf(t, c, "stale"))
}

func TestHandler_Handle_StaleInformerValueDoesNotHideAPendingWrite(t *testing.T) {
	a1 := rankedPod("a1", "node-a", math.MaxInt32, time.Now())
	a2 := rankedPod("a2", "node-a", math.MaxInt32-1, time.Now())
	c := newClient(t, true, node("node-a", "zone-a"), a1, a2)
	h := zone.NewHandler(c)
	log := zap.New()

	deleting := markTerminating(t, c, "a1")
	require.NoError(t, h.Handle(context.Background(), log, deleting, deployment()))
	require.Equal(t, math.MaxInt32, costOf(t, c, "a2"))

	a3 := readyPod("a3", "node-a")
	require.NoError(t, c.Create(context.Background(), a3))
	require.NoError(t, h.Handle(context.Background(), log, a3.DeepCopy(), deployment()))

	assert.Equal(t, math.MaxInt32, costOf(t, c, "a2"))
	assert.Equal(t, math.MaxInt32-1, costOf(t, c, "a3"))
}

func TestHandler_Handle_ACostChangedByOthersReplacesTheLastWrite(t *testing.T) {
	a1 := rankedPod("a1", "node-a", math.MaxInt32, time.Now())
	a2 := readyPod("a2", "node-a")
	c := newClient(t, false, node("node-a", "zone-a"), a1, a2)
	h := zone.NewHandler(c)
	log := zap.New()

	require.NoError(t, h.Handle(context.Background(), log, a2.DeepCopy(), deployment()))
	require.Equal(t, math.MaxInt32-1, costOf(t, c, "a2"))

	other := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: "a2"}, other))
	controller.ApplyPodDeletionCost(other, math.MaxInt32)
	require.NoError(t, c.Update(context.Background(), other))

	require.NoError(t, h.Handle(context.Background(), log, a1.DeepCopy(), deployment()))

	assert.ElementsMatch(t, []int{math.MaxInt32, math.MaxInt32 - 1}, []int{costOf(t, c, "a1"), costOf(t, c, "a2")})
}

func TestHandler_Handle_NodeLookupErrorIsReturned(t *testing.T) {
	a1 := readyPod("a1", "node-a")
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node("node-a", "zone-a"), a1).
		WithIndex(&corev1.Pod{}, controller.PodToRSIndex, func(crclient.Object) []string { return []string{string(rsUID)} }).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
				if key.Name == "node-a" {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	assert.Error(t, zone.NewHandler(c).Handle(context.Background(), zap.New(), a1.DeepCopy(), deployment()))
}

func TestHandler_Handle_OnlyTheReconciledPodGetsANewCost(t *testing.T) {
	ready := readyPod("ready", "node-a")
	starting := readyPod("starting", "node-a")
	starting.Status.Conditions[0].Status = corev1.ConditionFalse
	c := newClient(t, false, node("node-a", "zone-a"), ready, starting)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), ready.DeepCopy(), deployment()))

	assert.Equal(t, math.MaxInt32, costOf(t, c, "ready"))
	p := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: "starting"}, p))
	assert.False(t, controller.HasPodDeletionCost(p))
}

func TestHandler_Handle_CostsSetByOthersAreLeftAlone(t *testing.T) {
	now := time.Now()
	foreign := rankedPod("foreign", "node-a", -100, now)
	ranked := rankedPod("ranked", "node-a", 3, now)
	stale := rankedPod("stale", "node-a", math.MaxInt32-1, now)
	patches := 0
	c := newCountingClient(t, false, &patches, node("node-a", "zone-a"), foreign, ranked, stale)
	h := zone.NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), stale.DeepCopy(), deployment()))

	assert.Equal(t, 1, patches)
	assert.Equal(t, math.MaxInt32, costOf(t, c, "stale"))
	assert.Equal(t, -100, costOf(t, c, "foreign"))
	assert.Equal(t, 3, costOf(t, c, "ranked"))
}
