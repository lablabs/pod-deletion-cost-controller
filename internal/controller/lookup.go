package controller

import (
	"context"
	"fmt"

	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logr "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	//PodToRSIndex index name for Pod to Rs
	PodToRSIndex = "spec.rsUID"
	// RsToDeploymentIndex index name for Rs to Deployment
	RsToDeploymentIndex = "spec.deploymentUID"
)

// createPodToRSIndex create index for mapping Pod to ReplicaSet owner reference UID
func createPodToRSIndex(mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Pod{}, PodToRSIndex, func(obj client.Object) []string {
		pod := obj.(*corev1.Pod)
		for _, owner := range pod.OwnerReferences {
			if owner.Kind == "ReplicaSet" {
				return []string{string(owner.UID)}
			}
		}
		return nil
	})
}

// createRsToDeploymentIndex create index for mapping ReplicaSet owner reference UID
func createRsToDeploymentIndex(mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(context.Background(), ReplicaSetMetadata(), RsToDeploymentIndex, func(obj client.Object) []string {
		for _, owner := range obj.GetOwnerReferences() {
			if owner.Kind == "Deployment" {
				return []string{string(owner.UID)}
			}
		}
		return nil
	})
}

func mapDeploymentToPodReconcileFunc(c client.Client) handler.MapFunc {
	return func(ctx context.Context, object client.Object) []reconcile.Request {
		log := logr.FromContext(ctx)
		if !IsEnabled(object) {
			return nil
		}
		rsList := ReplicaSetMetadataList()
		if err := c.List(ctx, rsList, client.MatchingFields{RsToDeploymentIndex: string(object.GetUID())}); err != nil {
			log.Error(err, "unable to list ReplicaSets")
			return nil
		}

		reqs := make([]reconcile.Request, 0)
		for _, rs := range rsList.Items {
			podList := &corev1.PodList{}
			if err := c.List(ctx, podList, client.MatchingFields{PodToRSIndex: string(rs.UID)}); err != nil {
				log.Error(err, "unable to list Pods")
				continue
			}
			for _, pod := range podList.Items {
				if !IsAccepted(&pod) {
					continue
				}
				if HasPodDeletionCost(&pod) {
					continue
				}
				reqs = append(reqs, reconcile.Request{
					NamespacedName: types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name},
				})
			}
		}

		return reqs
	}
}

// ListPodsByOwnerRSIndex lists every Pod in the Pod's namespace that shares its
// owning ReplicaSet, resolved through the PodToRSIndex field index. When the Pod
// has no owning ReplicaSet the list is left untouched and no error is returned,
// so callers must treat an empty result as "nothing to rank" rather than an error.
func ListPodsByOwnerRSIndex(ctx context.Context, c client.Client, pod *corev1.Pod, list *corev1.PodList, opts ...client.ListOption) error {
	var rsUID types.UID
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "ReplicaSet" {
			rsUID = owner.UID
			break
		}
	}

	if rsUID == "" {
		return nil
	}

	opts = append(opts,
		client.InNamespace(pod.Namespace),
		client.MatchingFields{PodToRSIndex: string(rsUID)},
	)
	return c.List(ctx, list, opts...)
}

// GetDeployment return deployment associated with Pod
func GetDeployment(ctx context.Context, c client.Client, pod *corev1.Pod) (*v1.Deployment, error) {
	var rsName string
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "ReplicaSet" {
			rsName = owner.Name
			break
		}
	}
	if rsName == "" {
		return nil, fmt.Errorf("pod %s/%s has no owning ReplicaSet", pod.Namespace, pod.Name)
	}

	rs := ReplicaSetMetadata()
	if err := c.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: rsName}, rs); err != nil {
		return nil, fmt.Errorf("get replicaset %s/%s: %w", pod.Namespace, rsName, err)
	}

	// 2) Find owning Deployment
	var deployName string
	for _, owner := range rs.OwnerReferences {
		if owner.Kind == "Deployment" {
			deployName = owner.Name
			break
		}
	}
	if deployName == "" {
		return nil, fmt.Errorf("replicaset %s/%s has no owning Deployment", rs.Namespace, rs.Name)
	}

	deploy := DeploymentMetadata()
	if err := c.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: deployName}, deploy); err != nil {
		return nil, fmt.Errorf("get deployment %s/%s: %w", rs.Namespace, deployName, err)
	}

	return &v1.Deployment{ObjectMeta: deploy.ObjectMeta}, nil
}
