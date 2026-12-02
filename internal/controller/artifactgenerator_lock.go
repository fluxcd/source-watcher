/*
Copyright 2026 The Flux authors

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
	"sync"

	ctrl "sigs.k8s.io/controller-runtime"

	gotkmeta "github.com/fluxcd/pkg/apis/meta"
	gotkconditions "github.com/fluxcd/pkg/runtime/conditions"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	swapi "github.com/fluxcd/source-watcher/api/v2/v1beta1"
)

// artifactLocker provides mutual exclusion between the reconciliations that
// write to the storage directory of the same ExternalArtifact. It never blocks,
// so that a busy ExternalArtifact does not hold up the controller workers.
// In-process locking is sufficient, as the storage is local to the controller
// instance and a single instance is active at a time when it is shared with
// other replicas. The zero value is ready to use.
type artifactLocker struct {
	mu   sync.Mutex
	held map[string]struct{}
}

// artifactLease holds the locks acquired by a single reconciliation.
// It must not be used concurrently.
type artifactLease struct {
	locker *artifactLocker
	keys   map[string]struct{}
}

// newLease returns a lease that holds no locks.
func (l *artifactLocker) newLease() *artifactLease {
	return &artifactLease{locker: l, keys: make(map[string]struct{})}
}

// tryAcquire locks the given keys, skipping the ones already held by the lease.
// When a key is held by another lease, it returns that key and false, without
// acquiring any of the given keys.
func (l *artifactLease) tryAcquire(keys ...string) (busy string, ok bool) {
	l.locker.mu.Lock()
	defer l.locker.mu.Unlock()

	for _, key := range keys {
		if _, own := l.keys[key]; own {
			continue
		}
		if _, held := l.locker.held[key]; held {
			return key, false
		}
	}

	if l.locker.held == nil {
		l.locker.held = make(map[string]struct{})
	}
	for _, key := range keys {
		l.locker.held[key] = struct{}{}
		l.keys[key] = struct{}{}
	}
	return "", true
}

// release unlocks all the keys held by the lease.
func (l *artifactLease) release() {
	l.locker.mu.Lock()
	defer l.locker.mu.Unlock()
	for key := range l.keys {
		delete(l.locker.held, key)
	}
	clear(l.keys)
}

// outputLockKeys returns the lock keys of the ExternalArtifacts
// published by the given requests.
func outputLockKeys(obj *swapi.ArtifactGenerator, reqs []artifactRequest) []string {
	keys := make([]string, 0, len(reqs))
	for i := range reqs {
		oa := &reqs[i].OutputArtifact
		keys = append(keys, inventoryKey(swapi.InventoryEntry{
			Kind:      sourcev1.ExternalArtifactKind,
			Name:      oa.Name,
			Namespace: obj.GetArtifactNamespace(oa),
		}))
	}
	return keys
}

// inventoryLockKeys returns the lock keys of the ExternalArtifacts
// found in the inventory.
func inventoryLockKeys(obj *swapi.ArtifactGenerator) []string {
	var keys []string
	for _, ref := range obj.Status.Inventory {
		if ref.Kind != swapi.NamespaceKind {
			keys = append(keys, inventoryKey(ref))
		}
	}
	return keys
}

// requeueBusy marks the object as not ready and requeues the reconciliation,
// as the given ExternalArtifact is locked by another ArtifactGenerator. The
// Ready condition must be False for the retry to be detected as drift.
func (r *ArtifactGeneratorReconciler) requeueBusy(ctx context.Context,
	obj *swapi.ArtifactGenerator, key string) ctrl.Result {
	msg := fmt.Sprintf("%s is being reconciled by another ArtifactGenerator", key)
	gotkconditions.MarkReconciling(obj, gotkmeta.ProgressingReason, "%s", msgInProgress)
	gotkconditions.MarkFalse(obj, gotkmeta.ReadyCondition, gotkmeta.DependencyNotReadyReason, "%s", msg)
	ctrl.LoggerFrom(ctx).Info(msg + ", retrying")
	return ctrl.Result{RequeueAfter: r.DependencyRequeueInterval}
}
