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
	"os"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gotkmeta "github.com/fluxcd/pkg/apis/meta"
	gotkconditions "github.com/fluxcd/pkg/runtime/conditions"
	gotktestsrv "github.com/fluxcd/pkg/testserver"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
)

// The current artifacts must never be garbage collected, whatever their age
// and the retention policy, while the previous ones are removed.
func TestArtifactGeneratorReconciler_GarbageCollectKeepsCurrent(t *testing.T) {
	tests := []struct {
		name    string
		ttl     time.Duration
		records int
		// clockSkew makes the previous artifacts newer than the current ones.
		clockSkew bool
	}{
		{
			name:    "older than the retention TTL",
			ttl:     time.Nanosecond,
			records: 2,
		},
		{
			name:    "no retention records",
			ttl:     time.Hour,
			records: 0,
		},
		{
			name:      "older than the previous artifact",
			ttl:       time.Hour,
			records:   1,
			clockSkew: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			reconciler := getArtifactGeneratorReconcilerWithRetention(tt.ttl, tt.records)

			ns, err := testEnv.CreateNamespace(ctx, "test-gc")
			g.Expect(err).ToNot(HaveOccurred())

			objKey := client.ObjectKey{Name: "gc", Namespace: ns.Name}
			obj := getArtifactGenerator(objKey)
			g.Expect(testClient.Create(ctx, obj)).To(Succeed())

			// Add the finalizer.
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: objKey})
			g.Expect(err).ToNot(HaveOccurred())

			var previous []string
			for _, revision := range []string{"1", "2", "3"} {
				files := []gotktestsrv.File{{Name: "app.yaml", Body: "revision: " + revision}}
				g.Expect(applyGitRepository(objKey, "main@sha256:"+revision, files)).To(Succeed())
				g.Expect(applyOCIRepository(objKey, "latest@sha256:"+revision, files)).To(Succeed())

				_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: objKey})
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(testClient.Get(ctx, objKey, obj)).To(Succeed())
				g.Expect(gotkconditions.IsReady(obj)).To(BeTrue())
				g.Expect(obj.Status.Inventory).To(HaveLen(2))

				var current []string
				for _, inv := range obj.Status.Inventory {
					ea := &sourcev1.ExternalArtifact{}
					g.Expect(testClient.Get(ctx, client.ObjectKey{Name: inv.Name, Namespace: inv.Namespace}, ea)).To(Succeed())
					g.Expect(gotkconditions.IsReady(ea)).To(BeTrue())
					g.Expect(previous).ToNot(ContainElement(ea.Status.Artifact.Path))
					g.Expect(testStorage.VerifyArtifact(*ea.Status.Artifact)).To(Succeed())
					current = append(current, ea.Status.Artifact.Path)
				}

				archives, err := findArtifactsInStorage(ns.Name)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(archives).To(ConsistOf(current))
				previous = current

				if tt.clockSkew {
					future := time.Now().Add(time.Minute)
					for _, p := range current {
						localPath := testStorage.LocalPath(gotkmeta.Artifact{Path: p})
						g.Expect(os.Chtimes(localPath, future, future)).To(Succeed())
					}
				}
			}
		})
	}
}

// getArtifactGeneratorReconcilerWithRetention returns a reconciler
// that uses the test storage with the given retention policy.
func getArtifactGeneratorReconcilerWithRetention(ttl time.Duration, records int) *ArtifactGeneratorReconciler {
	storage := *testStorage
	storage.ArtifactRetentionTTL = ttl
	storage.ArtifactRetentionRecords = records
	reconciler := getArtifactGeneratorReconciler()
	reconciler.Storage = &storage
	return reconciler
}
