package zone

import (
	"context"
	"math"
	"testing"

	"github.com/lablabs/pod-deletion-cost-controller/internal/controller"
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

func internalFixture(t *testing.T, cost int, patches *int) (crclient.Client, *corev1.Pod, *appv1.Deployment) {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p", Namespace: "default", UID: "uid-p",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs", UID: "rs-uid"}},
		},
		Spec:   corev1.PodSpec{NodeName: "node-a"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	controller.ApplyPodDeletionCost(pod, cost)
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{TopologyZoneAnnotation: "zone-a"}}}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(n, pod).
		WithIndex(&corev1.Pod{}, controller.PodToRSIndex, func(crclient.Object) []string { return []string{"rs-uid"} }).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, patch crclient.Patch, opts ...crclient.PatchOption) error {
				*patches++
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	dep := &appv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "default"}}
	return c, pod, dep
}

func TestHandler_Handle_PatchesWhenTheInformerShowsTheTargetButTheLastWriteDiffers(t *testing.T) {
	patches := 0
	c, pod, dep := internalFixture(t, math.MaxInt32, &patches)
	h := NewHandler(c)
	listed := current(t, c)
	h.cache.Set(pod.UID, lastWrite{cost: math.MaxInt32 - 1, resourceVersion: listed.ResourceVersion})

	require.NoError(t, h.Handle(context.Background(), zap.New(), listed, dep))

	assert.Equal(t, 1, patches)
	assert.True(t, h.cache.Has(pod.UID))
}

func TestHandler_Handle_ClearsTheCacheOnceTheInformerShowsTheWrite(t *testing.T) {
	patches := 0
	c, pod, dep := internalFixture(t, math.MaxInt32-1, &patches)
	h := NewHandler(c)

	require.NoError(t, h.Handle(context.Background(), zap.New(), pod.DeepCopy(), dep))
	require.True(t, h.cache.Has(pod.UID))

	require.NoError(t, h.Handle(context.Background(), zap.New(), current(t, c), dep))

	assert.Equal(t, 1, patches)
	assert.False(t, h.cache.Has(pod.UID))
}

func TestHandler_Handle_ForgetsTheLastWriteOfAFinishedPod(t *testing.T) {
	patches := 0
	c, pod, dep := internalFixture(t, math.MaxInt32, &patches)
	h := NewHandler(c)
	listed := current(t, c)
	h.cache.Set(pod.UID, lastWrite{cost: math.MaxInt32 - 5, resourceVersion: listed.ResourceVersion})
	listed.Status.Phase = corev1.PodSucceeded
	require.NoError(t, c.Status().Update(context.Background(), listed))

	require.NoError(t, h.Handle(context.Background(), zap.New(), listed, dep))

	assert.False(t, h.cache.Has(pod.UID))
	assert.Zero(t, patches)
}

func current(t *testing.T, c crclient.Client) *corev1.Pod {
	t.Helper()
	p := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "p"}, p))
	return p
}
