package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/kustomize"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"go.yaml.in/yaml/v4"
	chartcommon "helm.sh/helm/v4/pkg/chart/common"
	chartcommonutil "helm.sh/helm/v4/pkg/chart/common/util"
	chartv2util "helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/engine"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	rbacv1ac "k8s.io/client-go/applyconfigurations/rbac/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	chrysopoeiav1 "github.com/helmetica-framework/chrysopoeia/api/v1"
	chrysopoeiav1ac "github.com/helmetica-framework/chrysopoeia/api/v1/applyconfiguration/api/v1"
	"github.com/helmetica-framework/chrysopoeia/pkg/claimdef"
)

type ReleaseController struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	// GVK is the GroupVersionKind of the resource that this controller manages.
	GVK schema.GroupVersionKind

	SourceControllerHostnameOverride string
}

//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;roles;rolebindings;clusterrolebindings,verbs=get;list;watch;create;update;patch

//+kubebuilder:rbac:groups=chrysopoeia.helmetica.io,resources=claimrevisions,verbs=get;list;watch
//+kubebuilder:rbac:groups=chrysopoeia.helmetica.io,resources=dependencygroups,verbs=get;list;watch
//+kubebuilder:rbac:groups=chrysopoeia.helmetica.io,resources=operatorharnesses,verbs=get;list;watch;create;update;patch;delete;deletecollection

//+kubebuilder:rbac:groups=helm.toolkit.fluxcd.io,resources=helmreleases,verbs=get;list;watch;update;patch;create;delete

const InstanceCleanupFinalizer = "chrysopoeia.io/instance-cleanup"

func NewReleaseController(sourceControllerHostnameOverride string) func() DynamicReconciler {
	return func() DynamicReconciler {
		return &ReleaseController{
			SourceControllerHostnameOverride: sourceControllerHostnameOverride,
		}
	}
}

func (r *ReleaseController) Reconcile(ctx context.Context, req reconcile.Request) (res ctrl.Result, err error) {
	l := log.FromContext(ctx).WithName("ReleaseController.Reconcile").WithValues("request", req)
	l.Info("Reconciling Claim")

	instanceNSName := r.instanceNamespaceName(req.NamespacedName)

	var claim unstructured.Unstructured
	claim.SetAPIVersion(r.GVK.GroupVersion().String())
	claim.SetKind(r.GVK.Kind)
	if err := r.Get(ctx, req.NamespacedName, &claim); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !claim.GetDeletionTimestamp().IsZero() {
		done, err := r.cleanupRelease(ctx, instanceNSName, claim.GetName())
		if err != nil {
			return ctrl.Result{}, err
		}
		if done && controllerutil.ContainsFinalizer(&claim, InstanceCleanupFinalizer) {
			if err := r.patchFinalizers(ctx, &claim, []string{}); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	if err := r.patchFinalizers(ctx, &claim, []string{InstanceCleanupFinalizer}); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to add finalizer %q: %w", InstanceCleanupFinalizer, err)
	}

	var revisions chrysopoeiav1.ClaimRevisionList
	if err := r.List(ctx, &revisions, client.InNamespace(req.Namespace), client.MatchingFields{ownerUIDField: string(claim.GetUID())}); err != nil {
		return ctrl.Result{}, err
	}
	sortByApprovalNewestFirst(revisions.Items)

	if len(revisions.Items) == 0 || revisions.Items[0].Spec.ApprovedAt == nil {
		l.Info("No approved ClaimRevision found, skipping release")
		return ctrl.Result{}, nil
	}
	revision := revisions.Items[0]

	return ctrl.Result{}, r.releaseAndUpdateStatus(ctx, claim, instanceNSName, revision)
}

func (r *ReleaseController) releaseAndUpdateStatus(ctx context.Context, claim unstructured.Unstructured, instanceNSName string, revision chrysopoeiav1.ClaimRevision) (retErr error) {
	var status string
	// the appliedRevision will only be set once the revision is observed in the release
	var revisionSeen bool
	var drifted bool

	defer func() {
		if retErr != nil && status == "" {
			status = "Error"
		} else if status == "" {
			status = "Unknown"
		}
		if retErr != nil {
			r.Recorder.Eventf(&claim, nil, corev1.EventTypeWarning, "ReleaseError", "ReleaseSync", "Failed to release: %s", retErr)
		}
		releaseStatusPatch := emptyUnstructured(&claim)
		releaseStatusPatchErr := errors.Join(
			unstructured.SetNestedField(releaseStatusPatch.Object, status, "status", "releaseStatus"),
			unstructured.SetNestedField(releaseStatusPatch.Object, instanceNSName, "status", "instanceNamespace"),
			r.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(releaseStatusPatch), client.FieldOwner("chrysopoeia:release-controller:status:release"), client.ForceOwnership),
		)

		var revisionStatusPatchErr error
		if revisionSeen {
			revisionStatusPatch := emptyUnstructured(&claim)
			revisionStatusPatchErr = errors.Join(
				unstructured.SetNestedField(revisionStatusPatch.Object, revision.GetName(), "status", "appliedRevision"),
				unstructured.SetNestedField(revisionStatusPatch.Object, drifted, "status", "driftDetected"),
				r.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(revisionStatusPatch), client.FieldOwner("chrysopoeia:release-controller:status:revision"), client.ForceOwnership),
			)
		}

		retErr = errors.Join(retErr, revisionStatusPatchErr, releaseStatusPatchErr)
	}()

	_, digest, found := strings.Cut(revision.Spec.Version, "@")
	if !found {
		return fmt.Errorf("invalid version format: %s", revision.Spec.Version)
	}

	if err := r.ensureRelease(ctx, claim, instanceNSName, digest, revision); err != nil {
		if errors.Is(err, errArtifactNotReady) {
			status = "OCIRepositoryError"
		}
		return err
	}

	var release helmv2.HelmRelease
	if err := r.Get(ctx, client.ObjectKey{Namespace: instanceNSName, Name: claim.GetName()}, &release); err != nil {
		if apierrors.IsNotFound(err) {
			status = "Pending"
			return nil
		}
		return err
	}
	if release.GetAnnotations()["chrysopoeia.io/revision-name"] != revision.GetName() || release.Generation > release.Status.LastAttemptedGeneration {
		status = "Pending"
		return nil
	}
	revisionSeen = true
	drifted = apimeta.IsStatusConditionTrue(release.Status.Conditions, helmv2.DriftedCondition)

	if cond := apimeta.FindStatusCondition(release.Status.Conditions, "Ready"); cond != nil {
		if cond.Status == metav1.ConditionTrue {
			status = "Ready"
		} else {
			status = cond.Reason
		}
	}

	return nil
}

func emptyUnstructured(o client.Object) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(o.GetObjectKind().GroupVersionKind())
	u.SetName(o.GetName())
	u.SetNamespace(o.GetNamespace())
	return u
}

func (r *ReleaseController) patchFinalizers(ctx context.Context, claimRef client.Object, finalizers []string) error {
	finalizerPatch := &unstructured.Unstructured{}
	finalizerPatch.SetGroupVersionKind(claimRef.GetObjectKind().GroupVersionKind())
	finalizerPatch.SetName(claimRef.GetName())
	finalizerPatch.SetNamespace(claimRef.GetNamespace())
	finalizerPatch.SetFinalizers(finalizers)
	finalizerPatch.SetUID(claimRef.GetUID()) // ensures we're not recreating the already deleted object because the cache has not yet caught up

	return r.Apply(ctx, client.ApplyConfigurationFromUnstructured(finalizerPatch), client.FieldOwner("chrysopoeia:release-controller:finalizers"))
}

func (r *ReleaseController) instanceNamespaceName(nsn types.NamespacedName) string {
	gvkh := sha256.New()
	idh := sha256.New()

	// Fprint doesn't add any sperators between the operators if they are strings.
	// Which could lead to subtle collisons. Adding a space in between avoids
	// that since, a space is not valid in these fields.
	_, _ = fmt.Fprintf(gvkh, "%s %s %s", r.GVK.Group, r.GVK.Version, r.GVK.Kind)
	_, _ = fmt.Fprintf(idh, "%s %s %s %s %s", r.GVK.Group, r.GVK.Version, r.GVK.Kind, nsn.Namespace, nsn.Name)

	kind := strings.ToLower(r.GVK.Kind)
	kind = kind[:min(len(kind), 32)]
	idHex := hex.EncodeToString(idh.Sum(nil))[:min(32, 48-len(kind))]

	return fmt.Sprintf("helx-%s-%x-%s", kind, gvkh.Sum(nil)[:4], idHex)
}

func (r *ReleaseController) cleanupRelease(ctx context.Context, helmNSName, claimName string) (done bool, err error) {
	l := log.FromContext(ctx).WithName("cleanupRelease")
	l.Info("Cleaning up release", "namespace", helmNSName)

	// The HelmRelease has to go first. Flux uninstalls the chart with the RBAC in the namespace, and
	// the operator needs its harness until the uninstall is done.
	hr := &helmv2.HelmRelease{}
	hr.SetNamespace(helmNSName)
	hr.SetName(claimName)

	if err := r.Delete(ctx, hr); err == nil {
		l.Info("Waiting for the HelmRelease to be uninstalled", "namespace", helmNSName, "name", claimName)
		return false, nil
	} else if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("unable to delete the HelmRelease %s/%s: %w", helmNSName, claimName, err)
	}

	var nsDelDOne, harnessDelDone bool

	if err := r.Delete(ctx, &corev1.Namespace{Name: helmNSName}); err != nil {
		if !apierrors.IsNotFound(err) {
			return done, err
		}
		nsDelDOne = true
	}

	// The harness of an operator instance is cluster-scoped, so the garbage collector does not remove
	// it with the instance namespace.
	hnm := client.MatchingLabels{operatorHarnessInstanceNamespaceLabel: helmNSName}
	if err := r.DeleteAllOf(ctx, &chrysopoeiav1.OperatorHarness{}, hnm); err != nil {
		return false, fmt.Errorf("unable to delete the OperatorHarness of %s: %w", helmNSName, err)
	}
	var remainingHarnesses chrysopoeiav1.OperatorHarnessList
	if err := r.List(ctx, &remainingHarnesses, hnm); err != nil {
		return false, fmt.Errorf("failed to query for remaining OperatorHarness objects: %w", err)
	}
	harnessDelDone = len(remainingHarnesses.Items) == 0

	return nsDelDOne && harnessDelDone, nil
}

func (r *ReleaseController) ensureRelease(ctx context.Context, instance unstructured.Unstructured, helmNSName string, digest string, revision chrysopoeiav1.ClaimRevision) error {
	const saName = "instance-admin"
	ownerOpt := client.FieldOwner(fmt.Sprintf("release-controller:%s:%s:%s:%s", r.GVK.Group, r.GVK.Version, r.GVK.Kind, instance.GetName()))

	commonAnnotations := map[string]string{
		"chrysopoeia.io/claim-apiVersion": instance.GetAPIVersion(),
		"chrysopoeia.io/claim-kind":       instance.GetKind(),
		"chrysopoeia.io/claim-namespace":  instance.GetNamespace(),
		"chrysopoeia.io/claim-name":       instance.GetName(),
		"chrysopoeia.io/claim-uid":        string(instance.GetUID()),
		"chrysopoeia.io/revision-name":    revision.GetName(),
	}
	commonLabels := map[string]string{
		"chrysopoeia.io/instance": "",
	}

	requires := extractRequires(instance)
	for _, ref := range requires {
		commonLabels[RequiresLabelPrefix+ref.ScopeName()] = ""
	}

	// `provides` only says that the chart ships the CRDs of a group, which is a chart of its own if the
	// operator does not bundle them. The provider label is what consumers are granted access to and
	// what the harness scopes, so it names the operator instance: it follows `manages`.
	provides := extractProvides(instance)
	isProvider := len(provides) > 0

	manages := extractManages(instance)
	for _, ref := range manages {
		commonLabels[ManagesLabelPrefix+ref.ScopeName()] = ""
	}

	if err := r.ensureOperatorHarness(ctx, instance, helmNSName, commonAnnotations, commonLabels, ownerOpt); err != nil {
		return fmt.Errorf("unable to ensure the OperatorHarness: %w", err)
	}

	// Only one bundle can provide (install) a certain CRD, so we need to resolve the CRDs of all providing groups to grant access to them.
	providedCRDs, err := r.resolveGroupCRDs(ctx, provides, true)
	if err != nil {
		return fmt.Errorf("unable to resolve providing dependency groups: %w", err)
	}
	// Requires does not need protection, the instance only needs to be able to deploy instances of those CRDs, which are protected by a dependency Harness.
	requiredCRDs, err := r.resolveGroupCRDs(ctx, requires, false)
	if err != nil {
		return fmt.Errorf("unable to resolve required dependency groups: %w", err)
	}

	providerRoleName := strings.Join([]string{"chrysopoeia", "provider", helmNSName}, ":")
	cr := rbacv1ac.
		ClusterRole(providerRoleName).
		WithAnnotations(commonAnnotations).
		WithLabels(commonLabels)
	// An empty resourceNames list matches every CRD in RBAC, so an instance that ships no CRDs gets no
	// rule at all instead of write access to all of them.
	if len(providedCRDs) > 0 {
		cr = cr.WithRules(
			rbacv1ac.PolicyRule().
				WithAPIGroups("apiextensions.k8s.io").
				WithResources("customresourcedefinitions").
				WithResourceNames(providedCRDs...).
				WithVerbs("*"),
		)
	}
	if err := r.Apply(ctx, cr, ownerOpt); err != nil {
		return err
	}
	crb := rbacv1ac.
		ClusterRoleBinding(providerRoleName).
		WithAnnotations(commonAnnotations).
		WithLabels(commonLabels).
		WithRoleRef(
			rbacv1ac.RoleRef().
				WithAPIGroup("rbac.authorization.k8s.io").
				WithKind("ClusterRole").
				WithName(providerRoleName),
		).WithSubjects(
		rbacv1ac.Subject().
			WithKind("ServiceAccount").
			WithName(saName).
			WithNamespace(helmNSName),
	)
	if err := r.Apply(ctx, crb, ownerOpt); err != nil {
		return err
	}

	namespaceLabels, err := r.appuioNamespaceLabels(ctx, instance)
	if err != nil {
		return fmt.Errorf("failed to get APPUiO namespace labels: %w", err)
	}
	maps.Copy(namespaceLabels, commonLabels)
	namespaceLabels["chrysopoeia.io/managed"] = ""
	namespaceLabels["chrysopoeia.io/instance"] = ""
	namespaceLabels["helmetica.io/monitoring"] = "instance"
	// TODO(bastjan) configurable instance NS label injection.
	namespaceLabels["openshift.io/user-monitoring"] = "false"
	namespaceLabels["openshift.io/cluster-monitoring"] = "false"
	if err := r.Apply(ctx,
		corev1ac.Namespace(helmNSName).
			WithAnnotations(commonAnnotations).
			WithLabels(namespaceLabels),
		ownerOpt); err != nil {
		return err
	}

	if err := r.Apply(ctx,
		corev1ac.ServiceAccount(saName, helmNSName).
			WithAnnotations(commonAnnotations).
			WithLabels(commonLabels),
		ownerOpt); err != nil {
		return err
	}

	adminRoleBinding := rbacv1ac.RoleBinding(fmt.Sprintf("%s-admin", saName), helmNSName).
		WithAnnotations(commonAnnotations).
		WithLabels(commonLabels).
		WithRoleRef(
			rbacv1ac.RoleRef().
				WithAPIGroup("rbac.authorization.k8s.io").
				WithKind("ClusterRole").
				WithName("admin"),
		).WithSubjects(
		rbacv1ac.Subject().
			WithKind("ServiceAccount").
			WithName(saName).
			WithNamespace(helmNSName),
	)
	if err := r.Apply(ctx, adminRoleBinding, ownerOpt); err != nil {
		return err
	}

	// Ensure CRDs required through a dependency group can be managed
	rbacRequires := make([]*rbacv1ac.PolicyRuleApplyConfiguration, 0, len(requiredCRDs))
	for _, crd := range requiredCRDs {
		resource, group, found := strings.Cut(crd, ".")
		if !found {
			return fmt.Errorf("invalid CRD name %q in a required dependency group", crd)
		}
		rbacRequires = append(
			rbacRequires, rbacv1ac.PolicyRule().
				WithAPIGroups(group).
				WithResources(resource).
				WithVerbs("*"),
		)
	}
	requiresRoleName := strings.Join([]string{"chrysopoeia", "requires"}, ":")
	requiresRole := rbacv1ac.
		Role("chrysopoeia:requires", helmNSName).
		WithAnnotations(commonAnnotations).
		WithLabels(commonLabels).
		WithRules(rbacRequires...)
	if err := r.Apply(ctx, requiresRole, ownerOpt); err != nil {
		return err
	}
	requiresRoleBinding := rbacv1ac.RoleBinding("chrysopoeia:requires-instance-admin", helmNSName).
		WithAnnotations(commonAnnotations).
		WithLabels(commonLabels).
		WithRoleRef(
			rbacv1ac.RoleRef().
				WithAPIGroup("rbac.authorization.k8s.io").
				WithKind("Role").
				WithName(requiresRoleName),
		).WithSubjects(
		rbacv1ac.Subject().
			WithKind("ServiceAccount").
			WithName(saName).
			WithNamespace(helmNSName),
	)
	if err := r.Apply(ctx, requiresRoleBinding, ownerOpt); err != nil {
		return err
	}

	claimSource, err := claimdef.FindDefinitionForClaim(ctx, r.Client, &instance)
	if err != nil {
		return fmt.Errorf("failed to load source of claim: %w", err)
	}
	const addlPermRoleName = "chrysopoeia:additional-permissions"
	addlPermRole := rbacv1ac.
		Role(addlPermRoleName, helmNSName).
		WithAnnotations(commonAnnotations).
		WithLabels(commonLabels)
	for _, rule := range claimSource.ClaimDefinition.Spec.InstancePermissions.AdditionalRules {
		addlPermRole = addlPermRole.WithRules(applyConfigFromPolicyRule(rule))
	}
	addlPermRoleBinding := rbacv1ac.RoleBinding(addlPermRoleName, helmNSName).
		WithAnnotations(commonAnnotations).
		WithLabels(commonLabels).
		WithRoleRef(
			rbacv1ac.RoleRef().
				WithAPIGroup("rbac.authorization.k8s.io").
				WithKind("Role").
				WithName(addlPermRoleName),
		).WithSubjects(
		rbacv1ac.Subject().
			WithKind("ServiceAccount").
			WithName(saName).
			WithNamespace(helmNSName),
	)
	addlPermCRName := fmt.Sprintf("chrysopoeia:additional-permissions:%s", helmNSName)
	addlPermClusterRole := rbacv1ac.
		ClusterRole(addlPermCRName).
		WithAnnotations(commonAnnotations).
		WithLabels(commonLabels)
	for _, rule := range claimSource.ClaimDefinition.Spec.InstancePermissions.AdditionalClusterRules {
		addlPermClusterRole = addlPermClusterRole.WithRules(applyConfigFromPolicyRule(rule))
	}
	addlPermClusterRoleBinding := rbacv1ac.ClusterRoleBinding(addlPermCRName).
		WithAnnotations(commonAnnotations).
		WithLabels(commonLabels).
		WithRoleRef(
			rbacv1ac.RoleRef().
				WithAPIGroup("rbac.authorization.k8s.io").
				WithKind("ClusterRole").
				WithName(addlPermCRName),
		).WithSubjects(
		rbacv1ac.Subject().
			WithKind("ServiceAccount").
			WithName(saName).
			WithNamespace(helmNSName),
	)
	if err := errors.Join(
		r.Apply(ctx, addlPermRole, ownerOpt),
		r.Apply(ctx, addlPermRoleBinding, ownerOpt),
		r.Apply(ctx, addlPermClusterRole, ownerOpt),
		r.Apply(ctx, addlPermClusterRoleBinding, ownerOpt),
	); err != nil {
		return fmt.Errorf("failed to setup additional permissions: %w", err)
	}

	artifactName := fmt.Sprintf("artifact-%s", strings.TrimPrefix(digest, "sha256:"))
	if cs := claimSource.OCIRepositoryCertSecret; cs != nil {
		ccs := corev1ac.Secret(artifactName+"-cert", helmNSName).WithData(cs.Data)
		if err := r.Apply(ctx, ccs, ownerOpt); err != nil {
			return err
		}
	}
	artifact := &sourcev1.OCIRepository{}
	artifact.SetGroupVersionKind(sourcev1.GroupVersion.WithKind("OCIRepository"))
	artifact.SetNamespace(helmNSName)
	artifact.SetName(artifactName)
	artifact.SetAnnotations(commonAnnotations)
	artifact.SetLabels(commonLabels)
	artifact.Spec.URL = revision.Spec.OCIUrl
	// We pin the artifact to the digest of the approved revision, and set a long interval to avoid unnecessary re-reconciliation.
	artifact.Spec.Interval = &metav1.Duration{Duration: 9 * 24 * time.Hour}
	artifact.Spec.Reference = &sourcev1.OCIRepositoryRef{
		Digest: digest,
	}
	if claimSource.OCIRepositoryCertSecret != nil {
		artifact.Spec.CertSecretRef = &fluxmeta.LocalObjectReference{Name: artifactName + "-cert"}
	}
	aac, err := runtime.DefaultUnstructuredConverter.ToUnstructured(artifact)
	if err != nil {
		return fmt.Errorf("failed to convert OCIRepository to unstructured: %w", err)
	}
	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: aac}), ownerOpt); err != nil {
		return err
	}

	releaseName := instance.GetName()
	helmReleaseName := releaseName
	if len(helmReleaseName) > 53 {
		sum := sha256.Sum256([]byte(helmReleaseName))
		helmReleaseName = fmt.Sprintf("%s-%x", helmReleaseName[:40], sum[:6])
	}
	releaseOptions, err := r.renderChartAndParseReleaseOptions(ctx, helmReleaseName, types.NamespacedName{Namespace: helmNSName, Name: artifactName}, revision)
	if err != nil {
		if errors.Is(err, errNonFinalArtifactNotReady) {
			return nil
		}
		return err
	}

	crdStrategy := helmv2.Skip
	if isProvider {
		crdStrategy = helmv2.CreateReplace
	}
	// https://fluxcd.io/flux/components/helm/helmreleases/#recommended-settings
	release := &helmv2.HelmRelease{
		Name:      releaseName,
		Namespace: helmNSName,
		Spec: helmv2.HelmReleaseSpec{
			// Use the same effective Helm release name as the pre-render.
			ReleaseName: helmReleaseName,
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				APIVersion: artifact.APIVersion,
				Kind:       artifact.Kind,
				Name:       artifact.GetName(),
			},
			CommonMetadata: &helmv2.CommonMetadata{
				Labels:      commonLabels,
				Annotations: commonAnnotations,
			},

			ServiceAccountName: saName,
			Interval:           metav1.Duration{Duration: 30 * time.Minute},
			DriftDetection: &helmv2.DriftDetection{
				Mode: helmv2.DriftDetectionWarn,
			},
			Install: &helmv2.Install{
				Strategy: &helmv2.InstallStrategy{
					Name:          "RetryOnFailure",
					RetryInterval: &metav1.Duration{Duration: 5 * time.Minute},
				},
				CRDs: crdStrategy,
			},
			Upgrade: &helmv2.Upgrade{
				Strategy: &helmv2.UpgradeStrategy{
					Name:          "RetryOnFailure",
					RetryInterval: &metav1.Duration{Duration: 5 * time.Minute},
				},
				CRDs: crdStrategy,
			},
			HealthCheckExprs: releaseOptions.healthCheckExprs,
		},
	}
	release.SetGroupVersionKind(helmv2.GroupVersion.WithKind("HelmRelease"))
	release.SetAnnotations(commonAnnotations)
	helmLabels := map[string]string{"chrysopoeia.io/managed": ""}
	maps.Copy(helmLabels, commonLabels)
	release.SetLabels(helmLabels)
	if len(revision.Spec.Values.Raw) > 0 {
		release.Spec.Values = revision.Spec.Values.DeepCopy()
	}

	hrac, err := runtime.DefaultUnstructuredConverter.ToUnstructured(release)
	if err != nil {
		return fmt.Errorf("failed to convert HelmRelease to unstructured: %w", err)
	}
	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: hrac}), ownerOpt); err != nil {
		return err
	}
	return nil
}

type releaseOptions struct {
	healthCheckExprs []kustomize.CustomHealthCheck
}

var errNonFinalArtifactNotReady = errors.New("artifact progressing")
var errArtifactNotReady = errors.New("artifact failing")

// renderChartAndParseReleaseOptions fetches the Helm chart from the specified OCI repository,
// renders it with the provided values, and parses any custom health checks from the rendered templates.
// It returns [errNonFinalArtifactNotReady] if the artifact is still progressing and not yet ready.
// If the artifact has failed, it returns [errArtifactNotReady].
func (r *ReleaseController) renderChartAndParseReleaseOptions(
	ctx context.Context,
	releaseName string,
	artifactRef types.NamespacedName,
	revision chrysopoeiav1.ClaimRevision,
) (*releaseOptions, error) {
	l := log.FromContext(ctx).WithName("ReleaseController.renderChartAndParseReleaseOptions").WithValues("artifact", artifactRef)

	afs := sourcev1.OCIRepository{}
	if err := r.Get(ctx, artifactRef, &afs); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("OCIRepository %s/%s not found: %w", artifactRef.Namespace, artifactRef.Name, errNonFinalArtifactNotReady)
		}
		return nil, err
	}
	// From what I was able to observe, the "Ready" condition being False indicates a likely final state for the artifact.
	if condition := apimeta.FindStatusCondition(afs.Status.Conditions, "Ready"); condition != nil && condition.Status == metav1.ConditionFalse {
		return nil, fmt.Errorf("OCIRepository %s/%s is not ready: (%s) %s: %w", afs.Namespace, afs.Name, condition.Reason, condition.Message, errArtifactNotReady)
	}
	if afs.Status.URL == "" {
		return nil, fmt.Errorf("OCIRepository %s/%s URL missing: %w", afs.Namespace, afs.Name, errNonFinalArtifactNotReady)
	}
	chart, err := fetchChart(ctx, afs.Status.URL, r.SourceControllerHostnameOverride)
	if err != nil {
		return nil, err
	}

	vals := chart.Values
	if len(revision.Spec.Values.Raw) > 0 {
		revisionVals := make(map[string]any)
		if err := json.Unmarshal(revision.Spec.Values.Raw, &revisionVals); err != nil {
			return nil, fmt.Errorf("failed to unmarshal values for pre-render: %w", err)
		}
		// revisionVals takes precedence
		vals = chartcommonutil.CoalesceTables(revisionVals, vals)
	}

	if err := chartv2util.ProcessDependencies(chart, vals); err != nil {
		return nil, fmt.Errorf("failed to process dependencies: %w", err)
	}

	caps := chartcommon.DefaultCapabilities.Copy()
	caps.APIVersions = append(caps.APIVersions, chrysopoeiav1.GroupVersion.String())
	renderVals, err := chartcommonutil.ToRenderValues(chart, vals, chartcommon.ReleaseOptions{
		Name:      releaseName,
		Namespace: artifactRef.Namespace,
	}, caps)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare values for pre-render: %w", err)
	}

	prerender, err := engine.Render(chart, renderVals)
	if err != nil {
		return nil, fmt.Errorf("failed pre-render: %w", err)
	}
	parseErrs := make([]error, 0)
	customHealthChecks := make([]chrysopoeiav1.CustomHealthCheck, 0)
	filesnames := slices.Collect(maps.Keys(prerender))
	slices.Sort(filesnames)
	for _, filename := range filesnames {
		yml := prerender[filename]
		if filepath.Base(filename) == "NOTES.txt" {
			continue
		}
		loader, err := yaml.NewLoader(strings.NewReader(yml))
		if err != nil {
			return nil, fmt.Errorf("failed pre-render: %w", err)
		}
		for i := 0; true; i++ {
			var doc map[string]any
			if err := loader.Load(&doc); err == io.EOF {
				break
			} else if err != nil {
				parseErrs = append(parseErrs, fmt.Errorf("%s:%d: %w", filename, i, err))
				if _, ok := errors.AsType[*yaml.LoadErrors](err); ok {
					continue
				}
				// Syntax errors can leave the loader at the same position indefinitely.
				break
			}

			switch new(unstructured.Unstructured{Object: doc}).GetObjectKind().GroupVersionKind() {
			case chrysopoeiav1.SchemeGroupVersion.WithKind("CustomHealthCheck"):
				jsonRaw, err := json.Marshal(doc)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal YAML doc: %w", err)
				}
				var chc chrysopoeiav1.CustomHealthCheck
				if err := json.Unmarshal(jsonRaw, &chc); err != nil {
					return nil, fmt.Errorf("failed to unmarshal YAML doc into CustomHealthCheck: %w", err)
				}
				customHealthChecks = append(customHealthChecks, chc)
			}
		}
	}
	if err := errors.Join(parseErrs...); err != nil {
		l.Info("Skipped some documents due to parse errors", "error", err)
	}

	var checks []kustomize.CustomHealthCheck
	for _, chc := range customHealthChecks {
		checks = append(checks, chc.Spec.Exprs...)
	}

	return &releaseOptions{healthCheckExprs: checks}, nil
}

// appuioNamespaceLabels returns a map of labels that are required on the APPUiO platform for its multi-tenant feautures.
// TODO: This might be done more generically eg. with CEL but whatever, sometimes the simplest solution is the best.
func (r *ReleaseController) appuioNamespaceLabels(ctx context.Context, claim unstructured.Unstructured) (map[string]string, error) {
	labels := map[string]string{
		"appuio.io/unmanaged-namespace": "",
	}

	var claimNS corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: claim.GetNamespace()}, &claimNS); err != nil {
		return nil, fmt.Errorf("failed to get namespace for claim %s: %w", claim.GetNamespace(), err)
	}

	const orgLabel = "appuio.io/organization"
	if org := claimNS.Labels[orgLabel]; org != "" {
		labels[orgLabel] = org
	}

	return labels, nil
}

func (r *ReleaseController) ControllerName() string {
	return "release-controller"
}

func (r *ReleaseController) SetupDynamicControllerWithWatches(dynCtrl controller.TypedController[reconcile.Request], mgr ctrl.Manager, gvk schema.GroupVersionKind) error {
	r.Client = mgr.GetClient()
	r.Scheme = mgr.GetScheme()
	r.Recorder = mgr.GetEventRecorder(eventRecorderName(r.ControllerName(), gvk))
	r.GVK = gvk

	target := &unstructured.Unstructured{}
	target.SetGroupVersionKind(gvk)

	if err := dynCtrl.Watch(source.TypedKind(mgr.GetCache(), client.Object(target), &handler.TypedEnqueueRequestForObject[client.Object]{})); err != nil {
		return fmt.Errorf("failed to watch target resource: %w", err)
	}
	if err := dynCtrl.Watch(source.TypedKind(mgr.GetCache(), &chrysopoeiav1.ClaimRevision{}, handler.TypedEnqueueRequestForOwner[*chrysopoeiav1.ClaimRevision](mgr.GetScheme(), mgr.GetRESTMapper(), target, handler.OnlyControllerOwner()))); err != nil {
		return fmt.Errorf("failed to watch ClaimRevision resource: %w", err)
	}
	if err := dynCtrl.Watch(source.TypedKind(mgr.GetCache(), &corev1.Namespace{}, handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, ns *corev1.Namespace) []reconcile.Request {
		return mapFromClaimAnnotations(ctx, ns)
	}))); err != nil {
		return fmt.Errorf("failed to watch Namespace resource: %w", err)
	}
	if err := dynCtrl.Watch(source.TypedKind(mgr.GetCache(), &helmv2.HelmRelease{}, handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, hr *helmv2.HelmRelease) []reconcile.Request {
		return mapFromClaimAnnotations(ctx, hr)
	}))); err != nil {
		return fmt.Errorf("failed to watch HelmRelease resource: %w", err)
	}
	if err := dynCtrl.Watch(source.TypedKind(mgr.GetCache(), &sourcev1.OCIRepository{}, handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, or *sourcev1.OCIRepository) []reconcile.Request {
		return mapFromClaimAnnotations(ctx, or)
	}))); err != nil {
		return fmt.Errorf("failed to watch HelmRelease resource: %w", err)
	}
	if err := dynCtrl.Watch(source.TypedKind(mgr.GetCache(), &chrysopoeiav1.OperatorHarness{}, handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, oh *chrysopoeiav1.OperatorHarness) []reconcile.Request {
		return mapFromClaimAnnotations(ctx, oh)
	}))); err != nil {
		return fmt.Errorf("failed to watch OperatorHarness resource: %w", err)
	}

	return nil
}

func mapFromClaimAnnotations(ctx context.Context, obj client.Object) []reconcile.Request {
	a := obj.GetAnnotations()
	instanceName := a["chrysopoeia.io/claim-name"]
	instanceNamespace := a["chrysopoeia.io/claim-namespace"]
	if instanceName != "" && instanceNamespace != "" {
		return []reconcile.Request{
			{Namespace: instanceNamespace, Name: instanceName},
		}
	}
	return nil
}

func extractRequires(revision unstructured.Unstructured) []chrysopoeiav1.DependencyGroupReference {
	return extractDependencies(revision, "requires")
}

func extractManages(revision unstructured.Unstructured) []chrysopoeiav1.DependencyGroupReference {
	return extractDependencies(revision, "manages")
}

func extractProvides(revision unstructured.Unstructured) []chrysopoeiav1.DependencyGroupReference {
	return extractDependencies(revision, "provides")
}

// extractDependencies reads the DependencyGroup references from `.spec.<key>` of an instance.
// References to anything but a DependencyGroup are ignored, there are none yet.
func extractDependencies(revision unstructured.Unstructured, key string) []chrysopoeiav1.DependencyGroupReference {
	dependencies, found, err := unstructured.NestedSlice(revision.Object, "spec", key)
	if err != nil || !found {
		return nil
	}

	refs := make([]chrysopoeiav1.DependencyGroupReference, 0, len(dependencies))
	for _, dependency := range dependencies {
		m, ok := dependency.(map[string]any)
		if !ok {
			continue
		}
		group, ok := m["dependencyGroup"].(map[string]any)
		if !ok {
			continue
		}
		name, ok := group["name"].(string)
		if !ok || name == "" {
			continue
		}
		alias, _ := group["as"].(string)
		refs = append(refs, chrysopoeiav1.DependencyGroupReference{Name: name, As: alias})
	}

	return refs
}

// ensureOperatorHarness harnesses the operator an instance deploys, if it manages a DependencyGroup.
// The harness scopes the operator to the label of the group's scope, so that it only ever sees the
// resources of the instances that requested that scope.
//
// The harness is named after the scope, not after the instance: an operator deployed a second time
// under an alias serves a different scope and so gets its own harness, while the same scope is
// always served by exactly one operator deployment.
func (r *ReleaseController) ensureOperatorHarness(
	ctx context.Context,
	instance unstructured.Unstructured,
	helmNSName string,
	annotations, labels map[string]string,
	ownerOpt client.FieldOwner,
) error {
	manages := extractManages(instance)
	if len(manages) == 0 {
		return nil
	}
	// `manages` holds at most one group, the CRD enforces it.
	scope := manages[0].ScopeName()

	harnessLabels := maps.Clone(labels)
	// The harness is cluster-scoped and cannot be owned by the namespaced instance, so it is tied to
	// the instance namespace by label and removed with it in cleanupRelease.
	harnessLabels[operatorHarnessInstanceNamespaceLabel] = helmNSName

	harness := chrysopoeiav1ac.
		OperatorHarness(scope).
		WithAnnotations(annotations).
		WithLabels(harnessLabels).
		WithSpec(
			chrysopoeiav1ac.OperatorHarnessSpec().
				WithScopeToLabel(RequiresLabelPrefix + scope).
				WithOperator(
					chrysopoeiav1ac.OperatorHarnessOperator().
						WithNamespace(helmNSName).
						// Every pod in the operator's own instance namespace belongs to the operator,
						// and the service accounts its chart creates are not known here.
						WithInjectProxyConfiguration(true),
				),
		)

	return r.Apply(ctx, harness, client.ForceOwnership, ownerOpt)
}

// resolveGroupCRDs returns the names of the CRDs bundled by the referenced DependencyGroups.
// Not all groups need to be accepted, only those of providers, CRDs are singletons and can't be installed by multiple bundles.
// For requires this does not matter, the instance only needs to be able to deploy instances of those CRDs, which are protected by a dependency Harness.
// For manages, the operator is scoped to the label of the group, so it can only see the instances that requested that scope.
func (r *ReleaseController) resolveGroupCRDs(ctx context.Context, refs []chrysopoeiav1.DependencyGroupReference, isProvider bool) ([]string, error) {
	var crds []string
	for _, ref := range refs {
		var group chrysopoeiav1.DependencyGroup
		if err := r.Get(ctx, client.ObjectKey{Name: ref.Name}, &group); err != nil {
			return nil, fmt.Errorf("unable to get DependencyGroup %q: %w", ref.Name, err)
		}
		if isProvider && group.Status.State != chrysopoeiav1.DependencyGroupAccepted {
			return nil, fmt.Errorf("DependencyGroup %q is not accepted, its state is %q", ref.Name, group.Status.State)
		}
		for _, crd := range group.Spec.CRDs {
			crds = append(crds, crd.Name)
		}
	}
	return crds, nil
}
