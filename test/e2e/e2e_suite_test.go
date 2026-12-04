//go:build e2e
// +build e2e

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"testing"
	"time"

	imagereflectorv1 "github.com/fluxcd/image-reflector-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	chrysopoeiav1 "github.com/helmetica-framework/chrysopoeia/api/v1"
)

var (
	// Optional Environment Variables:
	// - CERT_MANAGER_INSTALL_SKIP=true: Skips CertManager installation during test setup.
	// These variables are useful if CertManager is already installed, avoiding
	// re-installation and conflicts.
	skipCertManagerInstall = os.Getenv("CERT_MANAGER_INSTALL_SKIP") == "true"
)

type E2ESuite struct {
	suite.Suite

	client client.WithWatch

	projectDir string
	buildDir   string

	ociRegistryPort int
	ociRegistryCert []byte
}

func (suite *E2ESuite) SetupSuite() {
	{
		scheme := runtime.NewScheme()
		suite.Require().NoError(chrysopoeiav1.AddToScheme(scheme))
		suite.Require().NoError(clientgoscheme.AddToScheme(scheme))
		conf, err := ctrl.GetConfig()
		suite.Require().NoError(err)
		c, err := client.NewWithWatch(conf, client.Options{Scheme: scheme})
		suite.Require().NoError(err)
		suite.client = c
	}

	suite.projectDir = getProjectDir(suite.T())
	buildDir, err := os.MkdirTemp(suite.projectDir, "chrysopoeia-e2e-")
	suite.Require().NoError(err)
	suite.buildDir = buildDir
	suite.T().Logf("Setting up E2E suite... projectDir=%s, buildDir=%s", suite.projectDir, suite.buildDir)

	if !skipCertManagerInstall && !isCertManagerCRDsInstalled(suite.T()) {
		installCertManager(suite.T())
	}
	if !isPrometheusOperatorCRDsInstalled(suite.T()) {
		installPrometheusOperatorCRDs(suite.T())
	}

	suite.T().Log("Building and uploading manager image to kind cluster...")
	buildAndUploadManagerImage(suite.T(), suite.projectDir, suite.buildDir)

	suite.T().Log("Building and uploading test controller image to kind cluster...")
	buildAndUploadTestControllerImage(suite.T(), suite.projectDir, suite.buildDir)

	suite.T().Log("Installing OCI registry...")
	suite.ociRegistryPort, suite.ociRegistryCert = installOCIRegistry(suite.T(), suite.client, suite.projectDir)

	suite.T().Log("Installing controller manager...")
	installControllerManager(suite.T(), suite.projectDir, suite.buildDir)
	requireDeploymentAvailable(suite.T(), "chrysopoeia-system", "chrysopoeia-controller-manager")
}

func (suite *E2ESuite) TearDownSuite() {
	suite.T().Log("Tearing down E2E suite...")

	suite.T().Log("Removing build directory:", suite.buildDir)
	suite.Require().NoError(os.RemoveAll(suite.buildDir))
}

func (suite *E2ESuite) TearDownTest() {
	if suite.T().Failed() {
		suite.T().Log("Test failed, fetching controller manager logs...")
		runAndLogToT(suite.T(), exec.Command("kubectl", "logs", "deployment.apps/chrysopoeia-controller-manager",
			"--namespace", "chrysopoeia-system",
		))
	}
}

type chartFluxRef struct {
	Namespace            string
	RepositoryGVK        schema.GroupVersionKind
	RepositoryName       string
	VersionDiscoveryGVK  schema.GroupVersionKind
	VersionDiscoveryName string
}

// buildAndUploadProxyChart builds the test Helm chart and uploads it to the local OCI registry.
// The charts renders everything in its values.yaml.raw.
func (suite *E2ESuite) buildAndUploadProxyChart() chartFluxRef {
	suite.T().Log("Building test chart...")
	cmd := exec.Command(
		"helm",
		"package",
		path.Join(suite.projectDir, "test/e2e/testdata/proxychart"),
	)
	cmd.Dir = suite.buildDir
	requireRun(suite.T(), cmd)

	suite.T().Log("Uploading test chart...")
	caFile := path.Join(suite.buildDir, "oci-registry-ca.crt")
	require.NoError(suite.T(), os.WriteFile(caFile, suite.ociRegistryCert, 0644))
	requireRun(suite.T(), exec.Command(
		"helm",
		"push",
		fmt.Sprintf("%s/proxychart-0.1.0.tgz", suite.buildDir),
		fmt.Sprintf("oci://localhost:%d/charts", suite.ociRegistryPort),
		"--ca-file", caFile,
	))

	suite.T().Log("Configuring test charts flux manifests...")
	optOwner := client.FieldOwner("e2e-test")

	suite.requireApply(
		corev1ac.Secret("oci-registry-ca", "chrysopoeia-system").
			WithStringData(map[string]string{
				"ca.crt": string(suite.ociRegistryCert),
			}),
		optOwner,
	)

	ocirepo := &sourcev1.OCIRepository{
		APIVersion: sourcev1.GroupVersion.String(),
		Kind:       "OCIRepository",
		Namespace:  "chrysopoeia-system",
		Name:       "proxychart",
		Spec: sourcev1.OCIRepositorySpec{
			Interval: &metav1.Duration{Duration: 12 * time.Hour},
			Timeout:  &metav1.Duration{Duration: 60 * time.Second},
			Provider: sourcev1.GenericOCIProvider,
			URL:      "oci://registry.oci-registry-system.svc:5000/charts/proxychart",
			Reference: &sourcev1.OCIRepositoryRef{
				SemVer: "0.1.0",
			},
			CertSecretRef: &fluxmeta.LocalObjectReference{
				Name: "oci-registry-ca",
			},
		},
	}
	oac, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ocirepo)
	suite.Require().NoError(err, "failed to convert OCIRepository to unstructured")
	suite.requireApply(client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: oac}), optOwner)

	imagerepo := &imagereflectorv1.ImageRepository{
		APIVersion: imagereflectorv1.GroupVersion.String(),
		Kind:       "ImageRepository",
		Namespace:  "chrysopoeia-system",
		Name:       "proxychart",
		Spec: imagereflectorv1.ImageRepositorySpec{
			ExclusionList: []string{
				"^.*\\.sig$",
				"^sha256-.+$",
			},
			Image:    "registry.oci-registry-system.svc:5000/charts/proxychart",
			Interval: metav1.Duration{Duration: 12 * time.Hour},
			Provider: sourcev1.GenericOCIProvider,
			CertSecretRef: &fluxmeta.LocalObjectReference{
				Name: "oci-registry-ca",
			},
		},
	}
	iac, err := runtime.DefaultUnstructuredConverter.ToUnstructured(imagerepo)
	suite.Require().NoError(err, "failed to convert ImageRepository to unstructured")
	suite.requireApply(client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: iac}), optOwner)

	return chartFluxRef{
		Namespace:            ocirepo.Namespace,
		RepositoryGVK:        sourcev1.GroupVersion.WithKind("OCIRepository"),
		RepositoryName:       ocirepo.Name,
		VersionDiscoveryGVK:  imagereflectorv1.GroupVersion.WithKind("ImageRepository"),
		VersionDiscoveryName: imagerepo.Name,
	}
}

// TestE2E runs the end-to-end (e2e) test suite for the project. These tests execute in an isolated,
// temporary environment to validate project changes with the purpose of being used in CI jobs.
// The default setup requires Kind, builds/loads the Manager Docker image locally, installs CertManager,
// and Prometheus Operator CRDs.
func TestE2E(t *testing.T) {
	suite.Run(t, new(E2ESuite))
}
