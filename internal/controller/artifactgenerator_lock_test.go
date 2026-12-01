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
	"path"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gotkmeta "github.com/fluxcd/pkg/apis/meta"
	gotkconditions "github.com/fluxcd/pkg/runtime/conditions"
	gotktestsrv "github.com/fluxcd/pkg/testserver"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	swapi "github.com/fluxcd/source-watcher/api/v2/v1beta1"
)

func TestArtifactLease(t *testing.T) {
	g := NewWithT(t)

	var l artifactLocker
	first, second := l.newLease(), l.newLease()

	busy, ok := first.tryAcquire("a", "b", "a")
	g.Expect(ok).To(BeTrue())
	g.Expect(busy).To(BeEmpty())

	// None of the keys are acquired when one of them is busy.
	busy, ok = second.tryAcquire("c", "b")
	g.Expect(ok).To(BeFalse())
	g.Expect(busy).To(Equal("b"))
	g.Expect(l.held).To(HaveLen(2))

	// The keys already held are skipped when extending the lease.
	_, ok = first.tryAcquire("b", "c")
	g.Expect(ok).To(BeTrue())

	// Releasing a lease does not affect the keys of other leases.
	_, ok = second.tryAcquire("d")
	g.Expect(ok).To(BeTrue())
	second.release()
	g.Expect(l.held).To(HaveLen(3))

	first.release()
	g.Expect(l.held).To(BeEmpty())
	_, ok = second.tryAcquire("a", "b", "c")
	g.Expect(ok).To(BeTrue())
	second.release()
	second.release()
	g.Expect(l.held).To(BeEmpty())
}

func TestArtifactLease_MutualExclusion(t *testing.T) {
	g := NewWithT(t)

	var l artifactLocker
	keySets := [][]string{{"a", "b"}, {"b", "a"}, {"c", "b"}, {"a", "c"}}
	var holders [3]atomic.Int32
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			keys := keySets[i%len(keySets)]
			for range 200 {
				lease := l.newLease()
				if _, ok := lease.tryAcquire(keys...); !ok {
					continue
				}
				for _, key := range keys {
					if n := holders[key[0]-'a'].Add(1); n != 1 {
						t.Errorf("key %s has %d holders", key, n)
					}
				}
				for _, key := range keys {
					holders[key[0]-'a'].Add(-1)
				}
				lease.release()
			}
		})
	}
	wg.Wait()
	g.Expect(l.held).To(BeEmpty())
}

// A generator must not wait for a busy ExternalArtifact, and the changes made
// to its spec must be reconciled when the ExternalArtifact is available.
func TestArtifactGeneratorReconciler_BusyArtifact(t *testing.T) {
	tests := []struct {
		name string
		// busyName is the ExternalArtifact locked by another generator.
		busyName    string
		pathPattern string
		outputName  string
		// update changes the spec while the ExternalArtifact is busy.
		update func(obj *swapi.ArtifactGenerator)
		// deleted removes the generator while the ExternalArtifact is busy.
		deleted bool
		// fetched is true when the output is known only after the sources
		// are fetched.
		fetched bool
	}{
		{
			name:       "output",
			busyName:   "new",
			outputName: "app",
			update: func(obj *swapi.ArtifactGenerator) {
				obj.Spec.OutputArtifacts[0].Name = "new"
			},
		},
		{
			name:       "orphan",
			busyName:   "app",
			outputName: "app",
			update: func(obj *swapi.ArtifactGenerator) {
				obj.Spec.OutputArtifacts[0].Name = "new"
			},
		},
		{
			name:        "path pattern output",
			busyName:    "new-app",
			pathPattern: "@git/apps/{app}",
			outputName:  "{app}",
			update: func(obj *swapi.ArtifactGenerator) {
				obj.Spec.OutputArtifacts[0].Name = "new-{app}"
			},
			fetched: true,
		},
		{
			name:       "deleted generator",
			busyName:   "app",
			outputName: "app",
			deleted:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			reconciler := getArtifactGeneratorReconciler()
			ns, err := testEnv.CreateNamespace(ctx, "test-busy")
			g.Expect(err).ToNot(HaveOccurred())

			objKey := client.ObjectKey{Name: "git", Namespace: ns.Name}
			obj := getArtifactGenerator(objKey)
			obj.Spec.Sources = []swapi.SourceReference{{Alias: "git", Kind: sourcev1.GitRepositoryKind, Name: objKey.Name}}
			obj.Spec.PathPattern = tt.pathPattern
			obj.Spec.OutputArtifacts = []swapi.OutputArtifact{{
				Name: tt.outputName,
				Copy: []swapi.CopyOperation{{From: "@git/**", To: "@artifact/"}},
			}}
			g.Expect(testClient.Create(ctx, obj)).To(Succeed())
			files := []gotktestsrv.File{{Name: "apps/app/app.yaml", Body: "kind: App"}}
			g.Expect(applyGitRepository(objKey, "main@sha256:1", files)).To(Succeed())
			for range 2 {
				_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: objKey})
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(testClient.Get(ctx, objKey, obj)).To(Succeed())
			g.Expect(gotkconditions.IsReady(obj)).To(BeTrue())

			// Make the changes while the ExternalArtifact is locked.
			other := reconciler.artifactLocks.newLease()
			_, ok := other.tryAcquire("ExternalArtifact/" + ns.Name + "/" + tt.busyName)
			g.Expect(ok).To(BeTrue())
			if tt.deleted {
				g.Expect(testClient.Delete(ctx, obj)).To(Succeed())
			} else {
				tt.update(obj)
				g.Expect(testClient.Update(ctx, obj)).To(Succeed())
			}

			// The source must not be fetched when the output is known upfront.
			repo := &sourcev1.GitRepository{}
			g.Expect(testClient.Get(ctx, objKey, repo)).To(Succeed())
			sourceFile := filepath.Join(testServer.Root(), path.Base(repo.Status.Artifact.URL))
			data, err := os.ReadFile(sourceFile)
			g.Expect(err).ToNot(HaveOccurred())
			if !tt.fetched {
				g.Expect(os.Remove(sourceFile)).To(Succeed())
			}

			// The generator is requeued on every attempt.
			for range 2 {
				res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: objKey})
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(res.RequeueAfter).To(Equal(reconciler.DependencyRequeueInterval))
				g.Expect(testClient.Get(ctx, objKey, obj)).To(Succeed())
				g.Expect(gotkconditions.IsFalse(obj, gotkmeta.ReadyCondition)).To(BeTrue())
				g.Expect(gotkconditions.GetReason(obj, gotkmeta.ReadyCondition)).To(Equal(gotkmeta.DependencyNotReadyReason))
				g.Expect(gotkconditions.GetMessage(obj, gotkmeta.ReadyCondition)).To(ContainSubstring(tt.busyName + " is being reconciled"))
				g.Expect(gotkconditions.GetReason(obj, gotkmeta.ReconcilingCondition)).To(Equal(gotkmeta.ProgressingWithRetryReason))
				g.Expect(obj.Status.Inventory).To(HaveLen(1))
				g.Expect(obj.Status.Inventory[0].Name).To(Equal("app"))
				// Only the keys of the other lease are locked.
				g.Expect(reconciler.artifactLocks.held).To(HaveLen(1))
			}
			g.Expect(os.WriteFile(sourceFile, data, 0o644)).To(Succeed())

			// The changes are reconciled after the lock is released.
			other.release()
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: objKey})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(reconciler.artifactLocks.held).To(BeEmpty())

			err = testClient.Get(ctx, client.ObjectKey{Name: "app", Namespace: ns.Name}, &sourcev1.ExternalArtifact{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			if tt.deleted {
				g.Expect(apierrors.IsNotFound(testClient.Get(ctx, objKey, obj))).To(BeTrue())
				return
			}
			g.Expect(testClient.Get(ctx, objKey, obj)).To(Succeed())
			g.Expect(gotkconditions.IsReady(obj)).To(BeTrue())
			g.Expect(obj.Status.Inventory).To(HaveLen(1))
			g.Expect(obj.Status.Inventory[0].Name).To(HavePrefix("new"))
			ea := &sourcev1.ExternalArtifact{}
			g.Expect(testClient.Get(ctx, client.ObjectKey{Name: obj.Status.Inventory[0].Name, Namespace: ns.Name}, ea)).To(Succeed())
			g.Expect(testStorage.VerifyArtifact(*ea.Status.Artifact)).To(Succeed())
		})
	}
}

// Two generators publishing the same ExternalArtifact must not remove
// the artifacts of each other when their reconciliations overlap.
func TestArtifactGeneratorReconciler_OverlappingPublish(t *testing.T) {
	retentions := []struct {
		name    string
		ttl     time.Duration
		records int
	}{
		{name: "retention TTL", ttl: time.Nanosecond, records: 2},
		{name: "retention records", ttl: time.Hour, records: 1},
	}
	// The name of the ExternalArtifact the second generator is about to
	// publish when the first generator runs the garbage collection.
	stages := []struct {
		name    string
		pauseAt string
	}{
		{name: "built", pauseAt: "shared"},
		{name: "published", pauseAt: "second-oci"},
	}

	for _, retention := range retentions {
		for _, stage := range stages {
			t.Run(stage.name+" during "+retention.name, func(t *testing.T) {
				g := NewWithT(t)
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()

				ns, err := testEnv.CreateNamespace(ctx, "test-overlap")
				g.Expect(err).ToNot(HaveOccurred())
				first := client.ObjectKey{Name: "first", Namespace: ns.Name}
				second := client.ObjectKey{Name: "second", Namespace: ns.Name}
				sharedKey := client.ObjectKey{Name: "shared", Namespace: ns.Name}
				createSharedArtifactGenerators(g, ctx, first, second, sharedKey.Name)

				reconciler := getArtifactGeneratorReconcilerWithRetention(retention.ttl, retention.records)
				for _, key := range []client.ObjectKey{first, second} {
					_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
					g.Expect(err).ToNot(HaveOccurred())
				}

				paused, resume := make(chan struct{}), make(chan struct{})
				secondDone := make(chan struct{})
				var secondResult reconcile.Result
				var secondErr error
				reconciler.Client = &overlapClient{Client: testClient, beforeStatusPatch: func(ea *sourcev1.ExternalArtifact) {
					switch {
					case ea.Spec.SourceRef.Name == first.Name && ea.Name == "first-oci":
						// Run the second generator right before the first one
						// runs the garbage collection. It must return instead
						// of reaching the given stage.
						go func() {
							defer close(secondDone)
							secondResult, secondErr = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: second})
						}()
						select {
						case <-paused:
						case <-secondDone:
						}
					case ea.Spec.SourceRef.Name == second.Name && ea.Name == stage.pauseAt:
						close(paused)
						<-resume
					}
				}}

				_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: first})
				close(resume)
				<-secondDone
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(secondErr).ToNot(HaveOccurred())
				expectNoDanglingArtifact(g, ctx, sharedKey)
				g.Expect(secondResult.RequeueAfter).To(Equal(reconciler.DependencyRequeueInterval))

				// The second generator takes over on retry.
				reconciler.Client = testClient
				_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: second})
				g.Expect(err).ToNot(HaveOccurred())
				expectSharedArtifact(g, ctx, sharedKey, second)
				g.Expect(reconciler.artifactLocks.held).To(BeEmpty())
			})
		}
	}
}

// A generator pruning an ExternalArtifact must not remove the artifact
// of another generator that publishes it at the same time.
func TestArtifactGeneratorReconciler_OverlappingPrune(t *testing.T) {
	tests := []struct {
		name  string
		prune func(g *WithT, ctx context.Context, obj *swapi.ArtifactGenerator)
	}{
		{
			name: "output removed",
			prune: func(g *WithT, ctx context.Context, obj *swapi.ArtifactGenerator) {
				obj.Spec.OutputArtifacts = obj.Spec.OutputArtifacts[1:]
				g.Expect(testClient.Update(ctx, obj)).To(Succeed())
			},
		},
		{
			name: "generator deleted",
			prune: func(g *WithT, ctx context.Context, obj *swapi.ArtifactGenerator) {
				g.Expect(testClient.Delete(ctx, obj)).To(Succeed())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			ns, err := testEnv.CreateNamespace(ctx, "test-overlap")
			g.Expect(err).ToNot(HaveOccurred())
			first := client.ObjectKey{Name: "first", Namespace: ns.Name}
			second := client.ObjectKey{Name: "second", Namespace: ns.Name}
			sharedKey := client.ObjectKey{Name: "shared", Namespace: ns.Name}
			createSharedArtifactGenerators(g, ctx, first, second, sharedKey.Name)

			reconciler := getArtifactGeneratorReconciler()
			for _, key := range []client.ObjectKey{first, first, second} {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				g.Expect(err).ToNot(HaveOccurred())
			}

			firstObj := &swapi.ArtifactGenerator{}
			g.Expect(testClient.Get(ctx, first, firstObj)).To(Succeed())
			tt.prune(g, ctx, firstObj)

			var secondResult reconcile.Result
			var secondErr error
			reconciler.Client = &overlapClient{Client: testClient, afterDelete: func(obj client.Object) {
				if obj.GetName() == "shared" {
					// Run the second generator before the first
					// one removes the artifact from storage.
					secondResult, secondErr = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: second})
				}
			}}

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: first})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(secondErr).ToNot(HaveOccurred())
			expectNoDanglingArtifact(g, ctx, sharedKey)
			g.Expect(secondResult.RequeueAfter).To(Equal(reconciler.DependencyRequeueInterval))

			// The second generator publishes the artifact on retry.
			reconciler.Client = testClient
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: second})
			g.Expect(err).ToNot(HaveOccurred())
			expectSharedArtifact(g, ctx, sharedKey, second)
			g.Expect(reconciler.artifactLocks.held).To(BeEmpty())
		})
	}
}

// expectNoDanglingArtifact verifies that the artifact is
// in storage if the ExternalArtifact exists.
func expectNoDanglingArtifact(g *WithT, ctx context.Context, key client.ObjectKey) {
	ea := &sourcev1.ExternalArtifact{}
	if err := testClient.Get(ctx, key, ea); apierrors.IsNotFound(err) {
		return
	} else {
		g.Expect(err).ToNot(HaveOccurred())
	}
	g.Expect(ea.Status.Artifact).ToNot(BeNil())
	g.Expect(testStorage.VerifyArtifact(*ea.Status.Artifact)).To(Succeed())
}

// expectSharedArtifact verifies that the ExternalArtifact is published
// by the given owner and that its artifact is in storage.
func expectSharedArtifact(g *WithT, ctx context.Context, key, owner client.ObjectKey) {
	obj := &swapi.ArtifactGenerator{}
	g.Expect(testClient.Get(ctx, owner, obj)).To(Succeed())
	ea := &sourcev1.ExternalArtifact{}
	g.Expect(testClient.Get(ctx, key, ea)).To(Succeed())
	g.Expect(ea.Labels).To(HaveKeyWithValue(swapi.ArtifactGeneratorLabel, string(obj.UID)))
	g.Expect(ea.Status.Artifact).ToNot(BeNil())
	g.Expect(obj.HasArtifactInInventory(ea.Name, ea.Namespace, ea.Status.Artifact.Digest)).To(BeTrue())
	g.Expect(testStorage.VerifyArtifact(*ea.Status.Artifact)).To(Succeed())
}

// overlapClient calls the hooks while reconciling ExternalArtifacts.
type overlapClient struct {
	client.Client
	beforeStatusPatch func(ea *sourcev1.ExternalArtifact)
	afterDelete       func(obj client.Object)
}

func (c *overlapClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	err := c.Client.Delete(ctx, obj, opts...)
	if c.afterDelete != nil {
		c.afterDelete(obj)
	}
	return err
}

func (c *overlapClient) Status() client.SubResourceWriter {
	return &overlapStatusWriter{SubResourceWriter: c.Client.Status(), client: c}
}

type overlapStatusWriter struct {
	client.SubResourceWriter
	client *overlapClient
}

func (w *overlapStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if ea, ok := obj.(*sourcev1.ExternalArtifact); ok && w.client.beforeStatusPatch != nil {
		w.client.beforeStatusPatch(ea)
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}
