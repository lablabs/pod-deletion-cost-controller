package zone

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/go-logr/logr"
	"github.com/lablabs/pod-deletion-cost-controller/internal/controller"
	"github.com/lablabs/pod-deletion-cost-controller/internal/expectations"
	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// maxZoneSize bounds the costs this handler writes. A cost below
	// MaxInt32-maxZoneSize was set by someone else and is left alone.
	maxZoneSize = 1 << 20
	// TypeAnnotation name of algo type
	TypeAnnotation = "zone"
	// DefaultHandlerTypeAnnotation define default, it means, alg type is not defined
	DefaultHandlerTypeAnnotation = ""
)

// NewHandler create new Handler
func NewHandler(client client.Client) *Handler {
	return &Handler{
		client: client,
		cache:  expectations.NewCache[types.UID, lastWrite](),
	}
}

// Handler handles reconcile loop for Pod/Deployment
type Handler struct {
	client client.Client
	cache  *expectations.Cache[types.UID, lastWrite]
}

// lastWrite is a cost this handler wrote, and the resourceVersion the pod had before the write.
type lastWrite struct {
	cost            int
	resourceVersion string
}

// AcceptType return accepted type of reconcile algorithm
func (h *Handler) AcceptType() []string {
	return []string{TypeAnnotation, DefaultHandlerTypeAnnotation}
}

// Handle keeps the costs of each zone dense: n live pods hold MaxInt32 down to
// MaxInt32-n+1. A pod that leaves frees a slot, and the zone's last pod moves into it.
func (h *Handler) Handle(ctx context.Context, log logr.Logger, pod *corev1.Pod, dep *v1.Deployment) error {
	podList := &corev1.PodList{}
	if err := controller.ListPodsByOwnerRSIndex(ctx, h.client, pod, podList, client.UnsafeDisableDeepCopy); err != nil {
		return fmt.Errorf("unable to list pods by rs: %w", err)
	}
	zones := make(map[string][]*corev1.Pod)
	nodeZones := make(map[string]string)
	for i := range podList.Items {
		p := &podList.Items[i]
		if controller.IsDeleting(p) || controller.IsFinished(p) || p.Spec.NodeName == "" {
			h.cache.Delete(p.UID)
			continue
		}
		zone, seen := nodeZones[p.Spec.NodeName]
		if !seen {
			node, err := h.getNode(ctx, p.Spec.NodeName)
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("unable to get node %s: %w", p.Spec.NodeName, err)
			}
			zone = GetSpreadByAnnotation(node, dep)
			nodeZones[p.Spec.NodeName] = zone
		}
		zones[zone] = append(zones[zone], p)
	}
	var errs []error
	for zone, pods := range zones {
		errs = append(errs, h.rankZone(ctx, log.WithValues("zone", zone), pod.UID, pods)...)
	}
	return errors.Join(errs...)
}

func (h *Handler) rankZone(ctx context.Context, log logr.Logger, reconciled types.UID, pods []*corev1.Pod) []error {
	var ranked []*corev1.Pod
	costs := make(map[types.UID]int)
	for _, p := range pods {
		cost, ok := h.knownCost(p)
		if ok && cost > math.MaxInt32-maxZoneSize && cost <= math.MaxInt32 {
			costs[p.UID] = cost
			ranked = append(ranked, p)
		} else if !ok && p.UID == reconciled {
			costs[p.UID] = math.MinInt
			ranked = append(ranked, p)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return costs[ranked[i].UID] > costs[ranked[j].UID] })

	lowest := math.MaxInt32 - len(ranked) + 1
	taken := make(map[int]bool)
	var movers []*corev1.Pod
	for _, p := range ranked {
		if c := costs[p.UID]; c >= lowest && !taken[c] {
			taken[c] = true
		} else {
			movers = append(movers, p)
		}
	}
	var errs []error
	slot := math.MaxInt32
	for _, p := range movers {
		for taken[slot] {
			slot--
		}
		taken[slot] = true
		target := p.DeepCopy()
		patch := client.MergeFrom(p)
		controller.ApplyPodDeletionCost(target, slot)
		if err := h.client.Patch(ctx, target, patch); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("unable to patch pod %s/%s: %w", p.Namespace, p.Name, err))
			}
			continue
		}
		h.cache.Set(p.UID, lastWrite{cost: slot, resourceVersion: p.ResourceVersion})
		log.WithValues("pod", p.Name, controller.PodDeletionCostAnnotation, slot).Info("updated")
	}
	return errs
}

// knownCost prefers the cost this handler last wrote while the informer still
// shows the pod as it was before that write.
func (h *Handler) knownCost(p *corev1.Pod) (int, bool) {
	last, has := h.cache.Get(p.UID)
	if has && p.ResourceVersion == last.resourceVersion {
		return last.cost, true
	}
	h.cache.Delete(p.UID)
	return controller.GetPodDeletionCost(p)
}

func (h *Handler) getNode(ctx context.Context, name string) (*corev1.Node, error) {
	node := controller.NodeMetadata()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		return nil, err
	}
	return &corev1.Node{ObjectMeta: node.ObjectMeta}, nil
}
