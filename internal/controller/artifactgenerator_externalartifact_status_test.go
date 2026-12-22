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
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gotkmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	swapi "github.com/fluxcd/source-watcher/api/v2/v1beta1"
	"github.com/fluxcd/source-watcher/v2/internal/builder"
)

func TestReconcileExternalArtifact_SkipsUnchangedStatus(t *testing.T) {
	g := NewWithT(t)
	reconciler := getArtifactGeneratorReconciler()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	tmpDir := t.TempDir()
	sourceDir := filepath.Join(tmpDir, "test")
	g.Expect(os.MkdirAll(sourceDir, 0o755)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(sourceDir, "test.yaml"), []byte("---"), 0o644)).To(Succeed())

	outputArtifact := &swapi.OutputArtifact{
		Name: "test-artifact",
		Copy: []swapi.CopyOperation{
			{From: "@test/test.yaml", To: "@artifact/"},
		},
	}
	sources := map[string]string{"test": sourceDir}

	artifact, err := builder.New(testStorage).Build(ctx, outputArtifact, sources, ns.Name, tmpDir)
	g.Expect(err).ToNot(HaveOccurred())
	artifact.Metadata = map[string]string{swapi.ArtifactOriginRevisionAnnotation: "main@sha1:aaaa"}

	obj := &swapi.ArtifactGenerator{
		Name:      "test-generator",
		Namespace: ns.Name,
	}
	auth := newAccessChecker(nil, obj, "")

	getEA := func() *sourcev1.ExternalArtifact {
		ea := &sourcev1.ExternalArtifact{}
		g.Expect(testClient.Get(ctx, client.ObjectKey{Name: outputArtifact.Name, Namespace: ns.Name}, ea)).To(Succeed())
		return ea
	}

	// The first reconciliation creates the ExternalArtifact and writes its status.
	_, _, err = reconciler.reconcileExternalArtifact(ctx, obj, outputArtifact, artifact, nil, nil, auth)
	g.Expect(err).ToNot(HaveOccurred())
	first := getEA()
	g.Expect(first.Status.Artifact).ToNot(BeNil())
	g.Expect(first.Status.Artifact.Digest).To(Equal(artifact.Digest))

	// Reconciling the same artifact with a newer LastUpdateTime must not
	// write the status, as only the timestamps would change.
	same := artifact.DeepCopy()
	same.LastUpdateTime = metav1.NewTime(artifact.LastUpdateTime.Add(time.Hour))
	_, _, err = reconciler.reconcileExternalArtifact(ctx, obj, outputArtifact, same, nil, nil, auth)
	g.Expect(err).ToNot(HaveOccurred())
	second := getEA()
	g.Expect(second.ResourceVersion).To(Equal(first.ResourceVersion))
	g.Expect(second.Status.Artifact.LastUpdateTime.Equal(&first.Status.Artifact.LastUpdateTime)).To(BeTrue())
	readyFirst := first.Status.Conditions[0]
	readySecond := second.Status.Conditions[0]
	g.Expect(readySecond.LastTransitionTime.Equal(&readyFirst.LastTransitionTime)).To(BeTrue())

	// A change of the origin revision metadata with the same digest must
	// still be written to the status.
	newOrigin := same.DeepCopy()
	newOrigin.Metadata = map[string]string{swapi.ArtifactOriginRevisionAnnotation: "main@sha1:bbbb"}
	_, _, err = reconciler.reconcileExternalArtifact(ctx, obj, outputArtifact, newOrigin, nil, nil, auth)
	g.Expect(err).ToNot(HaveOccurred())
	third := getEA()
	g.Expect(third.ResourceVersion).ToNot(Equal(second.ResourceVersion))
	g.Expect(third.Status.Artifact.Metadata).To(Equal(newOrigin.Metadata))

	// A change of the exported inputs must be written to the status.
	inputs := map[string]*apiextensionsv1.JSON{"key": {Raw: []byte(`{"a":1}`)}}
	_, _, err = reconciler.reconcileExternalArtifact(ctx, obj, outputArtifact, newOrigin, nil, inputs, auth)
	g.Expect(err).ToNot(HaveOccurred())
	fourth := getEA()
	g.Expect(fourth.ResourceVersion).ToNot(Equal(third.ResourceVersion))
	g.Expect(fourth.Status.ExportedInputs).To(HaveKey("key"))

	// The same exported inputs, encoded differently, must not be written.
	reencoded := map[string]*apiextensionsv1.JSON{"key": {Raw: []byte(`{ "a": 1 }`)}}
	_, _, err = reconciler.reconcileExternalArtifact(ctx, obj, outputArtifact, newOrigin, nil, reencoded, auth)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(getEA().ResourceVersion).To(Equal(fourth.ResourceVersion))
}

func TestExternalArtifactStatusUpToDate(t *testing.T) {
	size := int64(10)
	otherSize := int64(20)
	now := metav1.Now()
	later := metav1.NewTime(now.Add(time.Hour))

	newStatus := func(ts metav1.Time) *sourcev1.ExternalArtifactStatus {
		s := size
		return &sourcev1.ExternalArtifactStatus{
			Artifact: &gotkmeta.Artifact{
				Digest:         "sha256:abc",
				Path:           "externalartifact/ns/name/abc.tar.gz",
				URL:            "http://localhost/externalartifact/ns/name/abc.tar.gz",
				Revision:       "latest@sha256:abc",
				LastUpdateTime: ts,
				Size:           &s,
				Metadata:       map[string]string{swapi.ArtifactOriginRevisionAnnotation: "main@sha1:aaaa"},
			},
			Conditions: []metav1.Condition{
				{
					Type:               gotkmeta.ReadyCondition,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: 1,
					LastTransitionTime: ts,
					Reason:             gotkmeta.SucceededReason,
					Message:            "Artifact is ready",
				},
			},
			ExportedInputs: map[string]*apiextensionsv1.JSON{"key": {Raw: []byte(`{"a":1,"b":"c"}`)}},
		}
	}

	tests := []struct {
		name     string
		current  *sourcev1.ExternalArtifactStatus
		mutate   func(s *sourcev1.ExternalArtifactStatus)
		expected bool
	}{
		{
			name:     "only timestamps differ",
			current:  newStatus(now),
			mutate:   func(s *sourcev1.ExternalArtifactStatus) {},
			expected: true,
		},
		{
			name:     "empty current status",
			current:  &sourcev1.ExternalArtifactStatus{},
			mutate:   func(s *sourcev1.ExternalArtifactStatus) {},
			expected: false,
		},
		{
			name:    "exported inputs re-encoded",
			current: newStatus(now),
			mutate: func(s *sourcev1.ExternalArtifactStatus) {
				s.ExportedInputs["key"] = &apiextensionsv1.JSON{Raw: []byte(`{"b": "c", "a": 1}`)}
			},
			expected: true,
		},
		{
			name:    "digest changed",
			current: newStatus(now),
			mutate: func(s *sourcev1.ExternalArtifactStatus) {
				s.Artifact.Digest = "sha256:def"
			},
			expected: false,
		},
		{
			name:    "revision changed",
			current: newStatus(now),
			mutate: func(s *sourcev1.ExternalArtifactStatus) {
				s.Artifact.Revision = "latest@sha256:def"
			},
			expected: false,
		},
		{
			name:    "size changed",
			current: newStatus(now),
			mutate: func(s *sourcev1.ExternalArtifactStatus) {
				s.Artifact.Size = &otherSize
			},
			expected: false,
		},
		{
			name:    "origin revision changed",
			current: newStatus(now),
			mutate: func(s *sourcev1.ExternalArtifactStatus) {
				s.Artifact.Metadata[swapi.ArtifactOriginRevisionAnnotation] = "main@sha1:bbbb"
			},
			expected: false,
		},
		{
			name:    "observed generation changed",
			current: newStatus(now),
			mutate: func(s *sourcev1.ExternalArtifactStatus) {
				s.Conditions[0].ObservedGeneration = 2
			},
			expected: false,
		},
		{
			name:    "condition status changed",
			current: newStatus(now),
			mutate: func(s *sourcev1.ExternalArtifactStatus) {
				s.Conditions[0].Status = metav1.ConditionFalse
			},
			expected: false,
		},
		{
			name:    "exported inputs changed",
			current: newStatus(now),
			mutate: func(s *sourcev1.ExternalArtifactStatus) {
				s.ExportedInputs["key"] = &apiextensionsv1.JSON{Raw: []byte(`{"a":2,"b":"c"}`)}
			},
			expected: false,
		},
		{
			name:    "exported inputs removed",
			current: newStatus(now),
			mutate: func(s *sourcev1.ExternalArtifactStatus) {
				s.ExportedInputs = nil
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			desired := newStatus(later)
			tt.mutate(desired)
			g.Expect(externalArtifactStatusUpToDate(tt.current, desired)).To(Equal(tt.expected))
		})
	}
}
