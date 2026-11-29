package zone

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"github.com/lablabs/pod-deletion-cost-controller/internal/controller"
	"github.com/lablabs/pod-deletion-cost-controller/internal/expectations"
	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// TypeAnnotation name of algo type
	TypeAnnotation = "zone"
	// DefaultHandlerTypeAnnotation define default, it means, alg type is not defined
	DefaultHandlerTypeAnnotation = ""
)

// NewHandler create new Handler
func NewHandler(client client.Client) *Handler {
	return &Handler{
		client: client,
		cache:  expectations.NewCache[types.UID, int](),
	}
}

// Handler handles reconcile loop for Pod/Deployment
type Handler struct {
	client client.Client
	cache  *expectations.Cache[types.UID, int]
}

// AcceptType return accepted type of reconcile algorithm
func (h *Handler) AcceptType() []string {
	return []string{TypeAnnotation, DefaultHandlerTypeAnnotation}
}

// Handle handles main Reconcile for zone
func (h *Handler) Handle(ctx context.Context, log logr.Logger, pod *corev1.Pod, dep *v1.Deployment) error {

	if controller.HasPodDeletionCost(pod) {
		h.cache.Delete(pod.UID)
		log.V(3).Info("clean cache, pod was sync")
		return nil
	}

	if controller.IsDeleting(pod) {
		return nil
	}

	cost, cached := h.cache.Get(pod.UID)
	if !cached {
		var err error
		cost, err = h.nextFreeCost(ctx, log, pod, dep)
		if err != nil {
			return err
		}
		h.cache.Set(pod.UID, cost)
	}

	patch := client.MergeFrom(pod.DeepCopy())
	controller.ApplyPodDeletionCost(pod, cost)
	err := h.client.Patch(ctx, pod, patch)
	if err != nil {
		return err
	}
	log.WithValues(controller.PodDeletionCostAnnotation, cost).Info("updated")
	return nil
}

func (h *Handler) nextFreeCost(ctx context.Context, log logr.Logger, pod *corev1.Pod, dep *v1.Deployment) (int, error) {
	pods := make([]corev1.Pod, 0)
	if err := h.listPodsInZone(ctx, log, dep, pod, &pods); err != nil {
		return 0, fmt.Errorf("unable to list pods: %w", err)
	}

	pool := NewDeletionCostPool()
	for _, p := range pods {
		if p.UID == pod.UID {
			continue
		}
		if cost, exist := controller.GetPodDeletionCost(&p); exist {
			pool.AddValue(cost)
			continue
		}
		if v, cached := h.cache.Get(p.UID); cached {
			pool.AddValue(v)
		}
	}
	cost, err := pool.FindNextFree()
	if err != nil {
		return 0, fmt.Errorf("unable to find next cost value: %w", err)
	}
	return cost, nil
}

func (h *Handler) listPodsInZone(
	ctx context.Context,
	log logr.Logger,
	deployment *v1.Deployment,
	pod *corev1.Pod,
	pods *[]corev1.Pod,
) error {
	podRecZoneAnn, err := h.getPodAnnotation(ctx, pod, deployment)
	if err != nil {
		return fmt.Errorf("unable to get pod annotation: %w", err)
	}
	podList := &corev1.PodList{}
	err = controller.ListPodsByOwnerRSIndex(ctx, h.client, pod, podList)
	if err != nil {
		return fmt.Errorf("unable to list pods by rs: %w", err)
	}

	nodeCache := make(map[string]*corev1.Node)
	for _, p := range podList.Items {
		nodeName := p.Spec.NodeName
		cachedNode, ok := nodeCache[nodeName]
		if !ok {
			node, err := h.getNode(ctx, nodeName)
			if err != nil {
				return err
			}
			nodeCache[nodeName] = node
			cachedNode = node
		}
		zoneAnn := GetSpreadByAnnotation(cachedNode, deployment)
		if podRecZoneAnn != zoneAnn {
			continue
		}
		*pods = append(*pods, p)
	}
	log.WithValues("node", pod.Spec.NodeName, "zone", podRecZoneAnn, "zone-pod-count", len(*pods))
	return nil
}

func (h *Handler) getPodAnnotation(ctx context.Context, pod *corev1.Pod, deployment *v1.Deployment) (string, error) {
	//Get zone for reconcile POD
	node, err := h.getNode(ctx, pod.Spec.NodeName)
	if err != nil {
		return "", err
	}
	return GetSpreadByAnnotation(node, deployment), nil
}

func (h *Handler) getNode(ctx context.Context, name string) (*corev1.Node, error) {
	node := controller.NodeMetadata()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		return nil, err
	}
	return &corev1.Node{ObjectMeta: node.ObjectMeta}, nil
}
