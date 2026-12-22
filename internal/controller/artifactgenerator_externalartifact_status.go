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
	"encoding/json"
	"maps"
	"reflect"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gotkmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
)

// externalArtifactStatusUpToDate reports whether the current status of an
// ExternalArtifact already holds the desired status. The artifact
// LastUpdateTime and the conditions LastTransitionTime are ignored, as the
// reconciler sets them to the current time on every run, and a status that
// differs only in those timestamps does not need to be written.
func externalArtifactStatusUpToDate(current, desired *sourcev1.ExternalArtifactStatus) bool {
	if current == nil || desired == nil {
		return false
	}
	return artifactEqualIgnoringTime(current.Artifact, desired.Artifact) &&
		conditionsEqualIgnoringTime(current.Conditions, desired.Conditions) &&
		exportedInputsEqual(current.ExportedInputs, desired.ExportedInputs)
}

// artifactEqualIgnoringTime compares two artifacts on every field except
// LastUpdateTime.
func artifactEqualIgnoringTime(a, b *gotkmeta.Artifact) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Digest != b.Digest ||
		a.Path != b.Path ||
		a.URL != b.URL ||
		a.Revision != b.Revision {
		return false
	}
	if (a.Size == nil) != (b.Size == nil) || (a.Size != nil && *a.Size != *b.Size) {
		return false
	}
	return maps.Equal(a.Metadata, b.Metadata)
}

// conditionsEqualIgnoringTime compares two lists of conditions on every
// field except LastTransitionTime, including ObservedGeneration.
func conditionsEqualIgnoringTime(a, b []metav1.Condition) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Type != b[i].Type ||
			a[i].Status != b[i].Status ||
			a[i].ObservedGeneration != b[i].ObservedGeneration ||
			a[i].Reason != b[i].Reason ||
			a[i].Message != b[i].Message {
			return false
		}
	}
	return true
}

// exportedInputsEqual compares two maps of exported inputs by their decoded
// JSON values, as the API server may re-encode the raw bytes it stores.
func exportedInputsEqual(a, b map[string]*apiextensionsv1.JSON) bool {
	if len(a) != len(b) {
		return false
	}
	for key, av := range a {
		bv, ok := b[key]
		if !ok {
			return false
		}
		if av == nil || bv == nil {
			if av != bv {
				return false
			}
			continue
		}
		var ad, bd any
		if err := json.Unmarshal(av.Raw, &ad); err != nil {
			return false
		}
		if err := json.Unmarshal(bv.Raw, &bd); err != nil {
			return false
		}
		if !reflect.DeepEqual(ad, bd) {
			return false
		}
	}
	return true
}
