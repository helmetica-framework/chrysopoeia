//go:build e2e
// +build e2e

package e2e

import (
	"encoding/json/v2"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	chrysopoeiav1ac "github.com/helmetica-framework/chrysopoeia/api/v1/applyconfiguration/api/v1"
)

func (suite *E2ESuite) TestCustomHealth() {
	fluxinfo := suite.buildAndUploadProxyChart()
	tmpNS := tmpNamespace(suite.T())

	suite.T().Log("Registering ClaimDefinition...")
	suite.requireApply(
		chrysopoeiav1ac.
			ClaimDefinition("healthcheck", fluxinfo.Namespace).
			WithSpec(chrysopoeiav1ac.ClaimDefinitionSpec().
				WithCRDNames(
					apiextv1.CustomResourceDefinitionNames{
						Kind:   "XChart",
						Plural: "xcharts",
					},
				).
				WithReference(
					chrysopoeiav1ac.SourceReference().
						WithAPIVersion(fluxinfo.RepositoryGVK.GroupVersion().String()).
						WithKind(fluxinfo.RepositoryGVK.Kind).
						WithName(fluxinfo.RepositoryName),
				).
				WithVersionDiscovery(
					chrysopoeiav1ac.VersionDiscovery().
						WithReference(
							chrysopoeiav1ac.DiscoveryReference().
								WithAPIVersion(fluxinfo.VersionDiscoveryGVK.GroupVersion().String()).
								WithKind(fluxinfo.VersionDiscoveryGVK.Kind).
								WithName(fluxinfo.VersionDiscoveryName)),
				)),
		client.FieldOwner("e2e-test"))

	suite.T().Log("Waiting for CRD to become ready...")
	requireRun(suite.T(),
		exec.Command(
			"kubectl",
			"wait",
			"crd/xcharts.healthcheck.helmetica-bundles.io",
			"--for=create",
			"--for=condition=Established",
			"--timeout", "1m",
		),
	)

	tests := []string{"Ready", "Progressing", "Error", "InvalidCELExpression", "InstallFailed-healthcheck-fail", "InstallFailed-yaml-syntax-error"}
	for _, instance := range tests {
		claim := new(unstructured.Unstructured)
		claim.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "healthcheck.helmetica-bundles.io",
			Version: "bundle",
			Kind:    "XChart",
		})
		claim.SetName(strings.ToLower(instance))
		claim.SetNamespace(tmpNS)
		raw := requireReadFile(suite.T(), path.Join(suite.projectDir, "test/e2e/testdata/healthcheck", instance+".yaml"))
		suite.Require().NoError(unstructured.SetNestedField(claim.Object, raw, "spec", "values", "raw"))
		suite.requireApply(client.ApplyConfigurationFromUnstructured(claim), client.FieldOwner("e2e-test"))
	}

	for _, instance := range tests {
		expected, _, _ := strings.Cut(instance, "-")
		requireRun(suite.T(),
			exec.Command(
				"kubectl",
				"wait",
				"-n", tmpNS,
				"xchart.healthcheck.helmetica-bundles.io", strings.ToLower(instance),
				"--for=jsonpath={.status.releaseStatus}="+expected,
				"--timeout", "1m",
			),
		)
	}

	eventsJson := requireRun(suite.T(),
		exec.Command(
			"kubectl",
			"events",
			"-n", tmpNS,
			"xchart.healthcheck.helmetica-bundles.io", "error",
			"-ojson",
		),
	)
	var events corev1.EventList
	suite.Require().NoError(json.Unmarshal([]byte(eventsJson), &events))
	suite.Assert().True(slices.ContainsFunc(events.Items, func(e corev1.Event) bool {
		return strings.Contains(e.Message, "Not today Satan")
	}), "expected event with message containing the render error")
}

func requireReadFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err, "failed to read file: %s", path)
	return string(data)
}
