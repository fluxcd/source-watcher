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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gotkmeta "github.com/fluxcd/pkg/apis/meta"
	gotkconditions "github.com/fluxcd/pkg/runtime/conditions"
	gotktestsrv "github.com/fluxcd/pkg/testserver"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	swapi "github.com/fluxcd/source-watcher/api/v2/v1beta1"
)

func TestArtifactGeneratorReconciler_Finalize(t *testing.T) {
	g := NewWithT(t)
	reconciler := getArtifactGeneratorReconciler()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Create a namespace
	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	// Create the ArtifactGenerator object
	objKey := client.ObjectKey{
		Name:      "test",
		Namespace: ns.Name,
	}
	obj := getArtifactGenerator(objKey)
	err = testClient.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the object with the finalizer
	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: objKey,
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.RequeueAfter).To(BeEquivalentTo(time.Millisecond))

	// Verify the finalizer was added
	err = testClient.Get(ctx, objKey, obj)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(obj.Finalizers).To(ContainElement(swapi.Finalizer))

	// Verify the object is in reconciling state
	g.Expect(gotkconditions.IsReconciling(obj)).To(BeTrue())
	g.Expect(gotkconditions.GetReason(obj, gotkmeta.ReadyCondition)).To(Equal(gotkmeta.ProgressingReason))

	// Delete the object to trigger finalization
	err = testClient.Delete(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Reconcile to free resources
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: objKey,
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.RequeueAfter).To(BeZero())

	// Verify the object has been deleted
	resultFinal := &swapi.ArtifactGenerator{}
	err = testClient.Get(ctx, objKey, resultFinal)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestArtifactGeneratorReconciler_FinalizeReferencesSurvivors(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	// A client whose Delete always fails, simulating an apiserver rejection
	// such as RBAC or an admission webhook. The objects must exist in the
	// fake cluster, otherwise they are treated as already deleted.
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "tenant", errors.New("forbidden"))
	kubeClient := fake.NewClientBuilder().
		WithScheme(NewTestScheme()).
		WithObjects(
			&corev1.Namespace{Name: "tenant"},
			&sourcev1.ExternalArtifact{Name: "ea", Namespace: "tenant"},
		).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				return forbidden
			},
		}).Build()

	reconciler := &ArtifactGeneratorReconciler{
		Client:         kubeClient,
		ControllerName: controllerName,
		Storage:        testStorage,
	}

	obj := &swapi.ArtifactGenerator{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "src", UID: "uid"},
		Spec: swapi.ArtifactGeneratorSpec{
			ServiceAccountName: "sa",
			ManagedNamespaces: &swapi.ManagedNamespaces{
				Prune:        true,
				AllowedNames: []string{"true"},
			},
		},
	}

	artifact := swapi.InventoryEntry{
		Kind: sourcev1.ExternalArtifactKind,
		Name: "ea", Namespace: "tenant", Filename: "ea.tar.gz",
	}
	namespace := swapi.InventoryEntry{
		Kind: swapi.NamespaceKind, Name: "tenant",
	}

	// Both entries are survivors when their deletion is not confirmed.
	survivors := reconciler.finalizeReferences(ctx, obj, []swapi.InventoryEntry{artifact, namespace}, newAllowAllAccessChecker(obj))
	g.Expect(survivors).To(ConsistOf(artifact, namespace))

	// Namespaces are not survivors when management is disabled.
	unmanaged := obj.DeepCopy()
	unmanaged.Spec.ManagedNamespaces = nil
	survivors = reconciler.finalizeReferences(ctx, unmanaged, []swapi.InventoryEntry{namespace}, newAllowAllAccessChecker(unmanaged))
	g.Expect(survivors).To(BeEmpty())

	// Namespaces are not deleted when pruning is disabled.
	noPrune := obj.DeepCopy()
	noPrune.Spec.ManagedNamespaces.Prune = false
	survivors = reconciler.finalizeReferences(ctx, noPrune, []swapi.InventoryEntry{namespace}, newAllowAllAccessChecker(noPrune))
	g.Expect(survivors).To(BeEmpty())
}

func TestArtifactGeneratorReconciler_Finalize_Disabled(t *testing.T) {
	g := NewWithT(t)
	reconciler := getArtifactGeneratorReconciler()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Create a namespace
	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	// Create the ArtifactGenerator object
	objKey := client.ObjectKey{
		Name:      "test",
		Namespace: ns.Name,
	}
	obj := getArtifactGenerator(objKey)
	obj.SetAnnotations(map[string]string{
		swapi.ReconcileAnnotation: swapi.DisabledValue,
	})
	err = testClient.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the object with the finalizer
	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: objKey,
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.RequeueAfter).To(BeEquivalentTo(time.Millisecond))

	// Verify the finalizer was added
	err = testClient.Get(ctx, objKey, obj)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(obj.Finalizers).To(ContainElement(swapi.Finalizer))

	// Reconcile disabled object
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: objKey,
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.RequeueAfter).To(BeZero())

	// Verify the object is marked as disabled
	err = testClient.Get(ctx, objKey, obj)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(gotkconditions.IsTrue(obj, gotkmeta.ReadyCondition)).To(BeTrue())
	g.Expect(gotkconditions.GetReason(obj, gotkmeta.ReadyCondition)).To(Equal(swapi.ReconciliationDisabledReason))

	// Delete the object to trigger finalization
	err = testClient.Delete(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Reconcile to free resources
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: objKey,
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.RequeueAfter).To(BeZero())

	// Verify the object has been deleted
	resultFinal := &swapi.ArtifactGenerator{}
	err = testClient.Get(ctx, objKey, resultFinal)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestArtifactGeneratorReconciler_PruneTakenOver(t *testing.T) {
	tests := []struct {
		name string
		// prune triggers the deletion of the taken over ExternalArtifact.
		prune func(g *WithT, ctx context.Context, obj *swapi.ArtifactGenerator)
	}{
		{
			name: "output removed from the previous owner",
			prune: func(g *WithT, ctx context.Context, obj *swapi.ArtifactGenerator) {
				obj.Spec.OutputArtifacts = obj.Spec.OutputArtifacts[1:]
				g.Expect(testClient.Update(ctx, obj)).To(Succeed())
			},
		},
		{
			name: "previous owner deleted",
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

			reconciler := getArtifactGeneratorReconciler()
			ns, err := testEnv.CreateNamespace(ctx, "test-takeover")
			g.Expect(err).ToNot(HaveOccurred())

			// Publish two ExternalArtifacts with the first generator, then
			// take over one of them with the second generator.
			oldKey := client.ObjectKey{Name: "old", Namespace: ns.Name}
			newKey := client.ObjectKey{Name: "new", Namespace: ns.Name}
			sharedKey := client.ObjectKey{Name: "old-git", Namespace: ns.Name}
			createSharedArtifactGenerators(g, ctx, oldKey, newKey, sharedKey.Name)
			for _, key := range []client.ObjectKey{oldKey, newKey} {
				for range 2 {
					_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
					g.Expect(err).ToNot(HaveOccurred())
				}
			}

			newObj := &swapi.ArtifactGenerator{}
			g.Expect(testClient.Get(ctx, newKey, newObj)).To(Succeed())
			before := &sourcev1.ExternalArtifact{}
			g.Expect(testClient.Get(ctx, sharedKey, before)).To(Succeed())
			g.Expect(before.Labels).To(HaveKeyWithValue(swapi.ArtifactGeneratorLabel, string(newObj.UID)))

			// Prune the ExternalArtifact from the first generator.
			oldObj := &swapi.ArtifactGenerator{}
			g.Expect(testClient.Get(ctx, oldKey, oldObj)).To(Succeed())
			g.Expect(oldObj.Status.Inventory).To(HaveLen(2))
			tt.prune(g, ctx, oldObj)
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: oldKey})
			g.Expect(err).ToNot(HaveOccurred())

			// The first generator no longer tracks the ExternalArtifact.
			err = testClient.Get(ctx, oldKey, oldObj)
			if err == nil {
				g.Expect(gotkconditions.IsReady(oldObj)).To(BeTrue())
				g.Expect(oldObj.Status.Inventory).To(HaveLen(1))
				g.Expect(oldObj.Status.Inventory[0].Name).To(Equal("old-oci"))
			} else {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
				// The ExternalArtifact that was not taken over is deleted.
				err = testClient.Get(ctx, client.ObjectKey{Name: "old-oci", Namespace: ns.Name}, &sourcev1.ExternalArtifact{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}

			// The object and the artifact of the second generator are intact.
			after := &sourcev1.ExternalArtifact{}
			g.Expect(testClient.Get(ctx, sharedKey, after)).To(Succeed())
			g.Expect(after.UID).To(Equal(before.UID))
			g.Expect(after.Status.Artifact).To(Equal(before.Status.Artifact))
			g.Expect(testStorage.VerifyArtifact(*after.Status.Artifact)).To(Succeed())
		})
	}
}

func TestArtifactGeneratorReconciler_FinalizeOwnership(t *testing.T) {
	generatorRef := func(name string) *gotkmeta.NamespacedObjectKindReference {
		return &gotkmeta.NamespacedObjectKindReference{
			APIVersion: swapi.GroupVersion.String(),
			Kind:       swapi.ArtifactGeneratorKind,
			Name:       name,
			Namespace:  "src",
		}
	}

	otherNamespaceRef := generatorRef("test")
	otherNamespaceRef.Namespace = "other"
	otherKindRef := generatorRef("test")
	otherKindRef.Kind = "OtherGenerator"

	tests := []struct {
		name      string
		label     string
		sourceRef *gotkmeta.NamespacedObjectKindReference
		deleted   bool
	}{
		{name: "owned", label: "uid", sourceRef: generatorRef("test"), deleted: true},
		{name: "label removed", sourceRef: generatorRef("test"), deleted: true},
		{name: "label and source reference removed", deleted: true},
		{name: "label removed with another kind of source", sourceRef: otherKindRef, deleted: true},
		{name: "taken over with the label removed", sourceRef: generatorRef("other")},
		{name: "owned with an outdated source reference", label: "uid", sourceRef: generatorRef("other"), deleted: true},
		{name: "label of the recreated owner", label: "old-uid", sourceRef: generatorRef("test"), deleted: true},
		{name: "taken over", label: "other-uid", sourceRef: generatorRef("other")},
		{name: "taken over from another namespace", label: "other-uid", sourceRef: otherNamespaceRef},
		{name: "taken over by another kind", label: "other-uid", sourceRef: otherKindRef},
		{name: "taken over without source reference", label: "other-uid"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()

			ea := &sourcev1.ExternalArtifact{Name: "ea", Namespace: "test-ownership"}
			ea.Spec.SourceRef = tt.sourceRef
			if tt.label != "" {
				ea.Labels = map[string]string{swapi.ArtifactGeneratorLabel: tt.label}
			}
			kubeClient := fake.NewClientBuilder().WithScheme(NewTestScheme()).WithObjects(ea).Build()
			reconciler := &ArtifactGeneratorReconciler{Client: kubeClient, Storage: testStorage}
			artifact := storeTestArtifact(g, ea.Namespace, ea.Name)

			obj := &swapi.ArtifactGenerator{Name: "test", Namespace: "src", UID: "uid"}
			ref := swapi.InventoryEntry{Kind: sourcev1.ExternalArtifactKind, Name: ea.Name, Namespace: ea.Namespace}
			survivors := reconciler.finalizeReferences(ctx, obj, []swapi.InventoryEntry{ref}, newAllowAllAccessChecker(obj))
			g.Expect(survivors).To(BeEmpty())

			err := kubeClient.Get(ctx, client.ObjectKeyFromObject(ea), &sourcev1.ExternalArtifact{})
			g.Expect(apierrors.IsNotFound(err)).To(Equal(tt.deleted))
			g.Expect(testStorage.ArtifactExist(artifact)).To(Equal(!tt.deleted))
		})
	}
}

// A takeover between the ownership check and the deletion
// must not result in the deletion of the ExternalArtifact.
func TestArtifactGeneratorReconciler_FinalizeConcurrentTakeover(t *testing.T) {
	g := NewWithT(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test-takeover")
	g.Expect(err).ToNot(HaveOccurred())

	ea := &sourcev1.ExternalArtifact{
		Name:      "ea",
		Namespace: ns.Name,
		Labels:    map[string]string{swapi.ArtifactGeneratorLabel: "uid"},
	}
	g.Expect(testClient.Create(ctx, ea)).To(Succeed())
	artifact := storeTestArtifact(g, ea.Namespace, ea.Name)

	reconciler := getArtifactGeneratorReconciler()
	reconciler.Client = &deleteHookClient{Client: testClient, hook: func() {
		takeover := ea.DeepCopy()
		takeover.Labels[swapi.ArtifactGeneratorLabel] = "other-uid"
		g.Expect(testClient.Update(ctx, takeover)).To(Succeed())
	}}

	obj := &swapi.ArtifactGenerator{Name: "test", Namespace: ns.Name, UID: "uid"}
	ref := swapi.InventoryEntry{Kind: sourcev1.ExternalArtifactKind, Name: ea.Name, Namespace: ea.Namespace}
	refs := []swapi.InventoryEntry{ref}
	g.Expect(reconciler.finalizeReferences(ctx, obj, refs, newAllowAllAccessChecker(obj))).To(Equal(refs))
	g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(ea), ea)).To(Succeed())
	g.Expect(ea.DeletionTimestamp).To(BeNil())
	g.Expect(testStorage.ArtifactExist(artifact)).To(BeTrue())

	// The retry detects the new owner and stops tracking the object.
	g.Expect(reconciler.finalizeReferences(ctx, obj, refs, newAllowAllAccessChecker(obj))).To(BeEmpty())
	g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(ea), ea)).To(Succeed())
	g.Expect(testStorage.ArtifactExist(artifact)).To(BeTrue())
}

// The delete permission must be required only for the ExternalArtifacts
// that are actually deleted.
func TestArtifactGeneratorReconciler_FinalizeAccess(t *testing.T) {
	tests := []struct {
		name      string
		owner     string
		denied    string
		survives  bool
		deleted   bool
		wantVerbs []string
	}{
		{name: "owned", owner: "uid", deleted: true, wantVerbs: []string{"get", "delete"}},
		{name: "owned without get", owner: "uid", denied: "get", survives: true, wantVerbs: []string{"get"}},
		{name: "owned without delete", owner: "uid", denied: "delete", survives: true, wantVerbs: []string{"get", "delete"}},
		{name: "taken over without get", owner: "other-uid", denied: "get", survives: true, wantVerbs: []string{"get"}},
		{name: "taken over without delete", owner: "other-uid", denied: "delete", wantVerbs: []string{"get"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()

			var verbs []string
			authClient := fake.NewClientBuilder().
				WithScheme(NewTestScheme()).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						review := obj.(*authzv1.SubjectAccessReview)
						verb := review.Spec.ResourceAttributes.Verb
						verbs = append(verbs, verb)
						review.Status.Allowed = verb != tt.denied
						return nil
					},
				}).Build()

			ea := &sourcev1.ExternalArtifact{
				Name:      "ea",
				Namespace: "test-finalize-access",
				Labels:    map[string]string{swapi.ArtifactGeneratorLabel: tt.owner},
			}
			kubeClient := fake.NewClientBuilder().WithScheme(NewTestScheme()).WithObjects(ea).Build()
			reconciler := &ArtifactGeneratorReconciler{Client: kubeClient, Storage: testStorage}
			artifact := storeTestArtifact(g, ea.Namespace, ea.Name)

			obj := &swapi.ArtifactGenerator{Name: "test", Namespace: "src", UID: "uid"}
			obj.Spec.ServiceAccountName = "sa"
			ref := swapi.InventoryEntry{Kind: sourcev1.ExternalArtifactKind, Name: ea.Name, Namespace: ea.Namespace}
			survivors := reconciler.finalizeReferences(ctx, obj, []swapi.InventoryEntry{ref}, newAccessChecker(authClient, obj, ""))
			g.Expect(survivors).To(HaveLen(map[bool]int{true: 1}[tt.survives]))
			g.Expect(verbs).To(Equal(tt.wantVerbs))

			err := kubeClient.Get(ctx, client.ObjectKeyFromObject(ea), &sourcev1.ExternalArtifact{})
			g.Expect(apierrors.IsNotFound(err)).To(Equal(tt.deleted))
			g.Expect(testStorage.ArtifactExist(artifact)).To(Equal(!tt.deleted))
		})
	}
}

// Moves an ExternalArtifact between generators as documented, with the previous
// owner being reconciled at every step.
func TestArtifactGeneratorReconciler_MoveArtifact(t *testing.T) {
	tests := []struct {
		name        string
		pathPattern bool
	}{
		{name: "spec artifacts"},
		{name: "path pattern", pathPattern: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			reconciler := getArtifactGeneratorReconciler()
			ns, err := testEnv.CreateNamespace(ctx, "test-move")
			g.Expect(err).ToNot(HaveOccurred())
			oldKey := client.ObjectKey{Name: "old", Namespace: ns.Name}
			newKey := client.ObjectKey{Name: "new", Namespace: ns.Name}
			sharedKey := client.ObjectKey{Name: "shared", Namespace: ns.Name}
			createSharedArtifactGenerators(g, ctx, oldKey, newKey, sharedKey.Name)

			reconcileAll := func(keys ...client.ObjectKey) {
				for _, key := range keys {
					_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
					g.Expect(err).ToNot(HaveOccurred())
				}
			}
			expectOwner := func(key client.ObjectKey) {
				obj := &swapi.ArtifactGenerator{}
				g.Expect(testClient.Get(ctx, key, obj)).To(Succeed())
				ea := &sourcev1.ExternalArtifact{}
				g.Expect(testClient.Get(ctx, sharedKey, ea)).To(Succeed())
				g.Expect(ea.Labels).To(HaveKeyWithValue(swapi.ArtifactGeneratorLabel, string(obj.UID)))
				g.Expect(testStorage.VerifyArtifact(*ea.Status.Artifact)).To(Succeed())
			}
			updateOld := func(update func(obj *swapi.ArtifactGenerator)) {
				obj := &swapi.ArtifactGenerator{}
				g.Expect(testClient.Get(ctx, oldKey, obj)).To(Succeed())
				update(obj)
				g.Expect(testClient.Update(ctx, obj)).To(Succeed())
			}

			if tt.pathPattern {
				updateOld(func(obj *swapi.ArtifactGenerator) {
					obj.Spec.PathPattern = "@old-git/apps/{app}"
					obj.Spec.OutputArtifacts = []swapi.OutputArtifact{{
						Name: "{app}",
						Copy: []swapi.CopyOperation{{From: "@old-git/apps/{app}/**", To: "@artifact/"}},
					}}
				})
				g.Expect(applyGitRepository(oldKey, "main@sha256:1", []gotktestsrv.File{
					{Name: "apps/shared/app.yaml", Body: "app: shared"},
					{Name: "apps/kept/app.yaml", Body: "app: kept"},
				})).To(Succeed())
			}
			reconcileAll(oldKey, oldKey)
			expectOwner(oldKey)

			// Disable the previous owner.
			updateOld(func(obj *swapi.ArtifactGenerator) {
				obj.SetAnnotations(map[string]string{swapi.ReconcileAnnotation: swapi.DisabledValue})
			})

			// Take over the ExternalArtifact with the new owner.
			reconcileAll(oldKey, newKey, newKey, oldKey)
			expectOwner(newKey)

			// Remove the artifact from the previous owner.
			if tt.pathPattern {
				g.Expect(applyGitRepository(oldKey, "main@sha256:2", []gotktestsrv.File{
					{Name: "apps/kept/app.yaml", Body: "app: kept"},
				})).To(Succeed())
			} else {
				updateOld(func(obj *swapi.ArtifactGenerator) {
					obj.Spec.OutputArtifacts = obj.Spec.OutputArtifacts[1:]
				})
			}
			reconcileAll(oldKey, newKey, oldKey)
			expectOwner(newKey)

			// Enable the previous owner.
			updateOld(func(obj *swapi.ArtifactGenerator) {
				obj.SetAnnotations(map[string]string{gotkmeta.ReconcileRequestAnnotation: "now"})
			})
			reconcileAll(oldKey, newKey, oldKey)
			expectOwner(newKey)

			oldObj := &swapi.ArtifactGenerator{}
			g.Expect(testClient.Get(ctx, oldKey, oldObj)).To(Succeed())
			g.Expect(gotkconditions.IsReady(oldObj)).To(BeTrue())
			g.Expect(oldObj.Status.Inventory).To(HaveLen(1))
			g.Expect(oldObj.Status.Inventory[0].Name).ToNot(Equal(sharedKey.Name))
		})
	}
}

// The artifact must be removed from storage only after the ExternalArtifact
// is deleted from the cluster, with failures being retried.
func TestArtifactGeneratorReconciler_FinalizeOrder(t *testing.T) {
	ref := swapi.InventoryEntry{
		Kind: sourcev1.ExternalArtifactKind, Name: "ea", Namespace: "test-finalize-order",
	}
	refs := []swapi.InventoryEntry{ref}
	obj := &swapi.ArtifactGenerator{Name: "test", Namespace: "src", UID: "uid"}

	expectDeleted := func(g *WithT, c client.Client) {
		err := c.Get(context.Background(), client.ObjectKey{Name: ref.Name, Namespace: ref.Namespace}, &sourcev1.ExternalArtifact{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	}

	t.Run("keeps the artifact when the object deletion fails", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		artifact := storeTestArtifact(g, ref.Namespace, ref.Name)

		fail := true
		kubeClient := fake.NewClientBuilder().
			WithScheme(NewTestScheme()).
			WithObjects(&sourcev1.ExternalArtifact{Name: ref.Name, Namespace: ref.Namespace}).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if fail {
						return errors.New("unavailable")
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
		reconciler := &ArtifactGeneratorReconciler{Client: kubeClient, Storage: testStorage}

		g.Expect(reconciler.finalizeReferences(ctx, obj, refs, newAllowAllAccessChecker(obj))).To(Equal(refs))
		g.Expect(testStorage.ArtifactExist(artifact)).To(BeTrue())

		fail = false
		g.Expect(reconciler.finalizeReferences(ctx, obj, refs, newAllowAllAccessChecker(obj))).To(BeEmpty())
		g.Expect(testStorage.ArtifactExist(artifact)).To(BeFalse())
		expectDeleted(g, kubeClient)
	})

	t.Run("keeps the artifact when the owner cannot be verified", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		artifact := storeTestArtifact(g, ref.Namespace, ref.Name)

		kubeClient := fake.NewClientBuilder().
			WithScheme(NewTestScheme()).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return errors.New("unavailable")
				},
			}).Build()
		reconciler := &ArtifactGeneratorReconciler{Client: kubeClient, Storage: testStorage}

		g.Expect(reconciler.finalizeReferences(ctx, obj, refs, newAllowAllAccessChecker(obj))).To(Equal(refs))
		g.Expect(testStorage.ArtifactExist(artifact)).To(BeTrue())
	})

	t.Run("retries the storage removal after the object is deleted", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("file permissions are not enforced for root")
		}
		g := NewWithT(t)
		ctx := context.Background()
		artifact := storeTestArtifact(g, ref.Namespace, ref.Name)
		dir := filepath.Dir(testStorage.LocalPath(artifact))
		g.Expect(os.Chmod(dir, 0o500)).To(Succeed())
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		kubeClient := fake.NewClientBuilder().
			WithScheme(NewTestScheme()).
			WithObjects(&sourcev1.ExternalArtifact{Name: ref.Name, Namespace: ref.Namespace}).
			Build()
		reconciler := &ArtifactGeneratorReconciler{Client: kubeClient, Storage: testStorage}

		g.Expect(reconciler.finalizeReferences(ctx, obj, refs, newAllowAllAccessChecker(obj))).To(Equal(refs))
		expectDeleted(g, kubeClient)

		g.Expect(os.Chmod(dir, 0o700)).To(Succeed())
		g.Expect(reconciler.finalizeReferences(ctx, obj, refs, newAllowAllAccessChecker(obj))).To(BeEmpty())
		g.Expect(testStorage.ArtifactExist(artifact)).To(BeFalse())
	})
}

// deleteHookClient calls the hook once, before deleting an object.
type deleteHookClient struct {
	client.Client
	hook func()
}

func (c *deleteHookClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if hook := c.hook; hook != nil {
		c.hook = nil
		hook()
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// createSharedArtifactGenerators creates two ArtifactGenerators and their
// sources, with the first output of both publishing the same ExternalArtifact.
func createSharedArtifactGenerators(g *WithT, ctx context.Context, first, second client.ObjectKey, sharedName string) {
	for _, key := range []client.ObjectKey{first, second} {
		obj := getArtifactGenerator(key)
		obj.Spec.OutputArtifacts[0].Name = sharedName
		g.Expect(testClient.Create(ctx, obj)).To(Succeed())

		files := []gotktestsrv.File{{Name: "app.yaml", Body: "generator: " + key.Name}}
		g.Expect(applyGitRepository(key, "main@sha256:"+key.Name, files)).To(Succeed())
		g.Expect(applyOCIRepository(key, "latest@sha256:"+key.Name, files)).To(Succeed())
	}
}

// storeTestArtifact writes an artifact file for the given
// ExternalArtifact in the test storage.
func storeTestArtifact(g *WithT, namespace, name string) gotkmeta.Artifact {
	artifact := testStorage.NewArtifactFor(sourcev1.ExternalArtifactKind,
		&metav1.ObjectMeta{Name: name, Namespace: namespace}, "", "test.tar.gz")
	g.Expect(testStorage.MkdirAll(artifact)).To(Succeed())
	g.Expect(testStorage.AtomicWriteFile(&artifact, strings.NewReader("test"), 0o600)).To(Succeed())
	return artifact
}
