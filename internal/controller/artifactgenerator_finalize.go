/*
Copyright 2025 The Flux authors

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

package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	gotkmeta "github.com/fluxcd/pkg/apis/meta"
	gotkstorage "github.com/fluxcd/pkg/artifact/storage"
	gotkconditions "github.com/fluxcd/pkg/runtime/conditions"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	swapi "github.com/fluxcd/source-watcher/api/v2/v1beta1"
)

// finalize handles the finalization of the object during deletion.
func (r *ArtifactGeneratorReconciler) finalize(ctx context.Context,
	obj *swapi.ArtifactGenerator,
	auth *accessChecker) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	// When the ServiceAccount that authorizes the managed objects is no longer
	// available, the controller cannot delete the cross-namespace
	// ExternalArtifacts and the managed namespaces. Rather than blocking the
	// deletion of the ArtifactGenerator indefinitely, the controller logs the
	// objects that cannot be pruned and proceeds with the finalization,
	// mirroring kustomize-controller.
	if r.needsServiceAccount(obj) && !r.serviceAccountExists(ctx, obj) {
		msg := "unable to prune managed objects, the ServiceAccount used for authorization is no longer available"
		log.Error(fmt.Errorf("ServiceAccount is missing, skipping pruning"), msg, "objects", obj.Status.Inventory)
		r.Eventf(obj, nil, corev1.EventTypeWarning, swapi.AccessDeniedReason, swapi.ActionReconcile.String(), "%s", msg)
		controllerutil.RemoveFinalizer(obj, swapi.Finalizer)
		log.Info("Removed finalizer", "finalizer", swapi.Finalizer)
		return ctrl.Result{}, nil
	}

	// Retry later if any of the ExternalArtifacts is being
	// reconciled by another ArtifactGenerator.
	lease := r.artifactLocks.newLease()
	defer lease.release()
	if key, ok := lease.tryAcquire(inventoryLockKeys(obj)...); !ok {
		return r.requeueBusy(ctx, obj, key), nil
	}

	// Delete the objects found in the inventory. Objects whose deletion is
	// not confirmed are kept in the inventory so the finalizer is retried on
	// the next reconciliation.
	survivors := r.finalizeReferences(ctx, obj, obj.Status.Inventory, auth)
	if len(survivors) > 0 {
		obj.Status.Inventory = survivors
		msg := fmt.Sprintf("failed to prune %d object(s), retrying", len(survivors))
		gotkconditions.MarkFalse(obj, gotkmeta.ReadyCondition, gotkmeta.PruneFailedReason, "%s", msg)
		r.Eventf(obj, nil, corev1.EventTypeWarning, gotkmeta.PruneFailedReason, swapi.ActionReconcile.String(), "%s", msg)
		return ctrl.Result{}, fmt.Errorf("failed to prune %d object(s)", len(survivors))
	}

	// Remove the finalizer.
	controllerutil.RemoveFinalizer(obj, swapi.Finalizer)
	log.Info("Removed finalizer", "finalizer", swapi.Finalizer)

	return ctrl.Result{}, nil
}

// finalizeReferences deletes the objects referenced in the provided list.
// ExternalArtifacts are deleted along with their associated artifacts in the
// storage backend. Managed namespaces are deleted only when pruning is enabled.
// It returns the references whose deletion was not confirmed by the API server,
// so the caller can keep them tracked and retry on the next reconciliation.
func (r *ArtifactGeneratorReconciler) finalizeReferences(ctx context.Context,
	obj *swapi.ArtifactGenerator,
	refs []swapi.InventoryEntry,
	auth *accessChecker) []swapi.InventoryEntry {
	log := ctrl.LoggerFrom(ctx)
	var survivors []swapi.InventoryEntry

	for _, ref := range refs {
		if ref.Kind == swapi.NamespaceKind {
			if !obj.ManagesNamespaces() || !obj.NamespacePrune() {
				log.Info("Skipping managed namespace deletion, pruning is disabled", "namespace", ref.Name)
				continue
			}
			if obj.Spec.ServiceAccountName == "" && r.DefaultServiceAccount == "" {
				log.Info("Skipping managed namespace deletion, no ServiceAccount configured", "namespace", ref.Name)
				continue
			}
			if err := r.deleteNamespace(ctx, obj, ref.Name, auth); err != nil {
				log.Error(err, "Failed to delete Namespace, will retry", "namespace", ref.Name)
				survivors = append(survivors, ref)
			}
			continue
		}

		if err := r.finalizeExternalArtifact(ctx, obj, ref, auth); err != nil {
			log.Error(err, "Failed to delete ExternalArtifact, will retry",
				"artifact", fmt.Sprintf("%s/%s/%s", sourcev1.ExternalArtifactKind, ref.Namespace, ref.Name))
			survivors = append(survivors, ref)
		}
	}
	return survivors
}

// finalizeExternalArtifact deletes the ExternalArtifact referenced in the
// provided entry, along with its associated artifact in the storage backend.
// ExternalArtifacts taken over by another ArtifactGenerator are left in place.
// It returns an error when the deletion was not confirmed by the API server,
// or when the artifact could not be removed from storage.
func (r *ArtifactGeneratorReconciler) finalizeExternalArtifact(ctx context.Context,
	obj *swapi.ArtifactGenerator,
	ref swapi.InventoryEntry,
	auth *accessChecker) error {
	log := ctrl.LoggerFrom(ctx)

	if err := auth.ensureExternalArtifactVerb(ctx, ref.Namespace, "get", ""); err != nil {
		return err
	}

	ea := &sourcev1.ExternalArtifact{}
	err := r.reader().Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: ref.Namespace}, ea)
	found := err == nil
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to get ExternalArtifact: %w", err)
	}

	if found && ownedByAnotherGenerator(obj, ea) {
		log.Info(fmt.Sprintf("Skipping %s/%s/%s deletion, it is owned by another ArtifactGenerator",
			sourcev1.ExternalArtifactKind, ref.Namespace, ref.Name))
		return nil
	}

	if err := auth.ensureExternalArtifactVerb(ctx, ref.Namespace, "delete", ""); err != nil {
		return err
	}

	// Delete from cluster, unless the object has changed since
	// its owner was verified.
	if found {
		if err := r.Client.Delete(ctx, ea, client.Preconditions{
			UID:             &ea.UID,
			ResourceVersion: &ea.ResourceVersion,
		}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to delete ExternalArtifact: %w", err)
		}
		log.Info(fmt.Sprintf("%s/%s/%s deleted from cluster", sourcev1.ExternalArtifactKind, ref.Namespace, ref.Name))
	}

	// Delete from storage only after the deletion of the object
	// was accepted by the API server.
	storagePath := gotkstorage.ArtifactPath(sourcev1.ExternalArtifactKind, ref.Namespace, ref.Name, "*")
	rmDir, err := r.Storage.RemoveAll(gotkmeta.Artifact{Path: storagePath})
	if err != nil {
		return fmt.Errorf("failed to delete artifact from storage: %w", err)
	}
	if rmDir != "" {
		log.Info(fmt.Sprintf("%s/%s/%s deleted from storage", sourcev1.ExternalArtifactKind, ref.Namespace, ref.Name), "path", rmDir)
	}

	return nil
}

// ownedByAnotherGenerator returns true when the ExternalArtifact was taken over
// by an ArtifactGenerator other than the given one. The source reference is
// checked along with the generator label, as the label holds an outdated UID
// when the ArtifactGenerator was recreated, e.g. restored from a backup, and
// it may have been removed.
func ownedByAnotherGenerator(obj *swapi.ArtifactGenerator, ea *sourcev1.ExternalArtifact) bool {
	owner := ea.Labels[swapi.ArtifactGeneratorLabel]
	if owner == string(obj.GetUID()) {
		return false
	}
	ref := ea.Spec.SourceRef
	if ref == nil || ref.Kind != swapi.ArtifactGeneratorKind {
		return owner != ""
	}
	return ref.Name != obj.Name || ref.Namespace != obj.Namespace
}

// addFinalizer sets the initial status conditions, adds the finalizer
// and requests an immediate requeue.
func (r *ArtifactGeneratorReconciler) addFinalizer(obj *swapi.ArtifactGenerator) (ctrl.Result, error) {
	controllerutil.AddFinalizer(obj, swapi.Finalizer)
	if obj.IsDisabled() {
		gotkconditions.MarkTrue(obj,
			gotkmeta.ReadyCondition,
			swapi.ReconciliationDisabledReason,
			"%s", msgInitSuspended)
	} else {
		gotkconditions.MarkUnknown(obj,
			gotkmeta.ReadyCondition,
			gotkmeta.ProgressingReason,
			"%s", msgInProgress)
		gotkconditions.MarkReconciling(obj,
			gotkmeta.ProgressingReason,
			"%s", msgInProgress)
	}

	return ctrl.Result{RequeueAfter: time.Millisecond}, nil
}
