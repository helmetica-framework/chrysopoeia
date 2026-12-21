package controllers

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// versionClaim is a claim carrying a spec.version and a status.version. nil
// leaves a field out entirely; a non-string value builds the malformed cases.
func versionClaim(t *testing.T, spec, status any) unstructured.Unstructured {
	t.Helper()

	var claim unstructured.Unstructured
	claim.SetAPIVersion("v1.juiceshop.helmetica-bundles.io/bundle")
	claim.SetKind("Juiceshop")
	claim.SetNamespace("default")
	claim.SetName("my-instance")

	if spec != nil {
		require.NoError(t, unstructured.SetNestedField(claim.Object, spec, "spec", "version"))
	}
	if status != nil {
		require.NoError(t, unstructured.SetNestedField(claim.Object, status, "status", "version"))
	}
	return claim
}

func juiceshopGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   "v1.juiceshop.helmetica-bundles.io",
		Version: "bundle",
		Kind:    "Juiceshop",
	}
}

// claimCRD is a generated claim CRD carrying the spec.version enum discovery
// writes, newest first.
func claimCRD(gvk schema.GroupVersionKind, versions ...string) apiextv1.CustomResourceDefinition {
	enum := make([]apiextv1.JSON, len(versions))
	for i, v := range versions {
		enum[i] = apiextv1.JSON{Raw: []byte(strconv.Quote(v))}
	}

	return apiextv1.CustomResourceDefinition{
		Name: strings.ToLower(gvk.Kind) + "s." + gvk.Group,
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group: gvk.Group,
			Names: apiextv1.CustomResourceDefinitionNames{Kind: gvk.Kind},
			Versions: []apiextv1.CustomResourceDefinitionVersion{{
				Name: gvk.Version,
				Schema: &apiextv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextv1.JSONSchemaProps{
						Type: "object",
						Properties: map[string]apiextv1.JSONSchemaProps{
							"spec": {
								Type: "object",
								Properties: map[string]apiextv1.JSONSchemaProps{
									"version": {Type: "string", Enum: enum},
								},
							},
						},
					},
				},
			}},
		},
	}
}

// revisionManagerWithCRDs is a RevisionManager backed by a client that indexes CRDs the way the
// manager does, so a lookup by group and kind resolves.
func revisionManagerWithCRDs(t *testing.T, crds ...apiextv1.CustomResourceDefinition) *RevisionManager {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, apiextv1.AddToScheme(scheme))

	objs := make([]client.Object, len(crds))
	for i := range crds {
		objs[i] = &crds[i]
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&apiextv1.CustomResourceDefinition{}, crdGroupKindField, indexCRDByGroupKind).
		WithObjects(objs...).
		Build()

	return &RevisionManager{Client: c}
}

func TestNewestAllowedVersion_TakesTheFirstEnumEntry(t *testing.T) {
	// Discovery sorts descending, so the first entry is the newest and nothing
	// here sorts anything.
	other := claimCRD(schema.GroupVersionKind{Group: "other.io", Version: "bundle", Kind: "Other"}, "9.9.9")
	r := revisionManagerWithCRDs(t, other, claimCRD(juiceshopGVK(), "2.1.0", "2.0.0"))

	got, err := r.newestAllowedVersion(t.Context(), juiceshopGVK())

	require.NoError(t, err)
	assert.Equal(t, "2.1.0", got, "and unquoted: the enum entries are raw JSON")
}

func TestNewestAllowedVersion_PicksTheCRDOfTheClaimsOwnKind(t *testing.T) {
	// Same kind in another group, and same group under another kind: neither
	// may answer for the claim.
	sameKind := claimCRD(schema.GroupVersionKind{Group: "other.io", Version: "bundle", Kind: "Juiceshop"}, "9.9.9")
	sameGroup := claimCRD(schema.GroupVersionKind{Group: juiceshopGVK().Group, Version: "bundle", Kind: "Other"}, "8.8.8")
	r := revisionManagerWithCRDs(t, sameKind, sameGroup, claimCRD(juiceshopGVK(), "2.1.0"))

	got, err := r.newestAllowedVersion(t.Context(), juiceshopGVK())

	require.NoError(t, err)
	assert.Equal(t, "2.1.0", got)
}

func TestNewestAllowedVersion_NoCRDForTheKindIsAnError(t *testing.T) {
	r := revisionManagerWithCRDs(t)

	got, err := r.newestAllowedVersion(t.Context(), juiceshopGVK())

	require.Error(t, err)
	assert.Empty(t, got)
	assert.Contains(t, err.Error(), "Juiceshop")
}

func TestNewestVersion_AnotherServedVersionIsNotUsed(t *testing.T) {
	// A claim served at bundle must not be answered from some other version's
	// schema, which may carry a different enum.
	crd := claimCRD(juiceshopGVK(), "2.1.0")
	crd.Spec.Versions[0].Name = "bundlev2"

	_, err := newestVersion(crd, juiceshopGVK())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "bundle")
}

func TestNewestVersion_AnEmptyEnumIsAnError(t *testing.T) {
	// Discovery found nothing. Returning "" would build a revision against
	// whatever tag the registry resolves by default.
	_, err := newestVersion(claimCRD(juiceshopGVK()), juiceshopGVK())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Juiceshop")
}

func TestResolveVersion_PinnedWins(t *testing.T) {
	// A user who pinned a version keeps it, whatever the framework selected
	// earlier and whatever is running.
	got, err := resolveVersion(versionClaim(t, "1.0.0", "2.0.0"), "1.5.0")

	require.NoError(t, err)
	assert.Equal(t, "1.0.0", got)
}

func TestResolveVersion_SelectedWinsOverWhatIsRunning(t *testing.T) {
	// A bump adept wrote is the one thing that moves a managed instance, so it
	// has to beat the version already running.
	got, err := resolveVersion(versionClaim(t, nil, "2.0.0"), "1.5.0")

	require.NoError(t, err)
	assert.Equal(t, "2.0.0", got)
}

func TestResolveVersion_WhatIsRunningDecidesWhenNothingElseDoes(t *testing.T) {
	// The stickiness case, and the reason current exists. This controller
	// reconciles on any claim edit, so without it an unrelated change to
	// spec.values would rebuild the instance on the newest version going.
	got, err := resolveVersion(versionClaim(t, nil, nil), "2.0.0")

	require.NoError(t, err)
	assert.Equal(t, "2.0.0", got)
}

func TestResolveVersion_NothingDecidesIt(t *testing.T) {
	// A claim with no revision yet. The caller reaches for the newest version
	// the schema allows only in this case, so a kind without version discovery
	// still reconciles as long as something here decides.
	got, err := resolveVersion(versionClaim(t, nil, nil), "")

	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestResolveVersion_EmptyStringsAreAbsent(t *testing.T) {
	// An empty spec.version is the marker for a managed instance, so present
	// but empty has to read the same as absent in both fields.
	got, err := resolveVersion(versionClaim(t, "", ""), "")

	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestResolveVersion_AMalformedPinIsAnError(t *testing.T) {
	_, err := resolveVersion(versionClaim(t, int64(3), nil), "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "version")
}

func TestResolveVersion_AMalformedSelectionIsAnError(t *testing.T) {
	// Falling through this would move the instance on the strength of a field
	// nobody could read.
	_, err := resolveVersion(versionClaim(t, nil, int64(3)), "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "version")
}

func TestVersionWithoutDigest(t *testing.T) {
	// The other half of the Cut release_controller.go:102 makes: that one wants
	// the digest, this one wants the version.
	assert.Equal(t, "2.1.0", versionWithoutDigest("2.1.0@sha256:abc123"))
	assert.Equal(t, "2.1.0", versionWithoutDigest("2.1.0"), "a revision without a digest")
	assert.Empty(t, versionWithoutDigest(""), "a claim with no revision yet")
}

func Test_platformValues(t *testing.T) {
	const configNs = "config"

	data := func(t *testing.T, values map[string]any) map[string]string {
		t.Helper()

		j, err := json.Marshal(values)
		require.NoError(t, err)
		return map[string]string{"values.json": string(j)}
	}

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	for _, tc := range []struct {
		name     string
		expected map[string]any
		cms      []corev1.ConfigMap
	}{
		{
			name:     "simple",
			expected: map[string]any{"distribution": "openshift", "alerting": map[string]any{"smtp": "configured"}},
			cms: []corev1.ConfigMap{
				{
					Name:      "distribution",
					Namespace: configNs,
					Annotations: map[string]string{
						platformValuesAnnotation: "0",
					},
					Data: data(t, map[string]any{"distribution": "openshift"}),
				}, {
					Name:      "alerting",
					Namespace: configNs,
					Annotations: map[string]string{
						platformValuesAnnotation: "0",
					},
					Data: data(t, map[string]any{"alerting": map[string]any{"smtp": "configured"}}),
				},
			},
		}, {
			name:     "values with higher priority override lower priority ones",
			expected: map[string]any{"distribution": "openshift"},
			cms: []corev1.ConfigMap{
				{
					Name:      "distribution-default",
					Namespace: configNs,
					Annotations: map[string]string{
						platformValuesAnnotation: "0",
					},
					Data: data(t, map[string]any{"distribution": "default"}),
				}, {
					Name:      "distribution",
					Namespace: configNs,
					Annotations: map[string]string{
						platformValuesAnnotation: "100",
					},
					Data: data(t, map[string]any{"distribution": "openshift"}),
				},
			},
		}, {
			name:     "values with same priority are alphabetically ordered",
			expected: map[string]any{"k": "a"},
			cms: []corev1.ConfigMap{
				{
					Name:      "a",
					Namespace: configNs,
					Annotations: map[string]string{
						platformValuesAnnotation: "0",
					},
					Data: data(t, map[string]any{"k": "a"}),
				}, {
					Name:      "b",
					Namespace: configNs,
					Annotations: map[string]string{
						platformValuesAnnotation: "0",
					},
					Data: data(t, map[string]any{"k": "b"}),
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := log.IntoContext(t.Context(), testr.New(t))
			c := fake.NewClientBuilder().WithScheme(scheme).Build()

			for _, cm := range tc.cms {
				require.NoError(t, c.Create(ctx, &cm))
			}

			if pvs, err := platformValues(ctx, c, configNs); assert.NoError(t, err) {
				assert.Equal(t, tc.expected, pvs)
			}
		})
	}
}
