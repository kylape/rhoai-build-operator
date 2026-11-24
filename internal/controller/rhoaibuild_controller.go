package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	rhoaiv1alpha1 "github.com/kylape/rhoai-build-operator/api/v1alpha1"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// RHOAIBuildReconciler reconciles a RHOAIBuild object.
type RHOAIBuildReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
}

// The resource represents the cluster's single managed installation;
// keep its permissions limited to the OLM objects it owns and observes.

// +kubebuilder:rbac:groups=dev.rhoai.openshift.io,resources=rhoaibuilds,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=dev.rhoai.openshift.io,resources=rhoaibuilds/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=dev.rhoai.openshift.io,resources=rhoaibuilds/finalizers,verbs=update

// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// +kubebuilder:rbac:groups=operators.coreos.com,resources=catalogsources,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=operators.coreos.com,resources=operatorgroups,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=operators.coreos.com,resources=subscriptions,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=operators.coreos.com,resources=installplans,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=operators.coreos.com,resources=clusterserviceversions,verbs=get;list;watch
// +kubebuilder:rbac:groups=packages.operators.coreos.com,resources=packagemanifests,verbs=get;list;watch

// +kubebuilder:rbac:groups=datasciencecluster.opendatahub.io,resources=datascienceclusters,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get

// +kubebuilder:rbac:groups=config.openshift.io,resources=clusterversions,verbs=get;list;watch

// Reconcile drives the RHOAIBuild phase machine:
//
//  1. Resolving: resolve the requested stream (or validate the pinned
//     digest) to pinned artifacts. GA builds resolve through the
//     redhat-operators catalog's PackageManifest; pre-release streams
//     resolve against quay.io/rhoai using Tracer's tag conventions.
//  2. Installing: ensure the installation namespace, registry credential
//     wiring, CatalogSource, OperatorGroup, and Subscription; approve
//     only the InstallPlan matching the selected artifacts.
//  3. Ready: wait for a healthy installed operator and its platform
//     components, then record the installed identity.
//  4. Updating (automaticUpdates): check daily for a newer build and
//     choose a normal OLM upgrade or a same-identity refresh.
//
// The full contract is in docs/design.md.
func (r *RHOAIBuildReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var build rhoaiv1alpha1.RHOAIBuild
	if err := r.Get(ctx, req.NamespacedName, &build); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// The resource represents the cluster's single managed installation.
	if build.Name != "default" {
		return r.block(ctx, &build, "UnsupportedName",
			fmt.Sprintf("only metadata.name %q is supported in this release, got %q", "default", build.Name), 0)
	}

	// Validate the request before touching anything.
	if err := validateSpec(&build); err != nil {
		logger.Info("rejecting RHOAIBuild spec", "error", err)
		return r.block(ctx, &build, "InvalidSpec", err.Error(), 0)
	}

	// Pre-release streams need the quay.io/rhoai resolution machinery
	// (Tracer tags, FBC fragments, registry credentials), which is not
	// implemented yet. GA delegation is available today.
	if build.Spec.FBCDigest != "" || build.Spec.BuildType != rhoaiv1alpha1.BuildTypeGA {
		return r.block(ctx, &build, "NotImplemented",
			fmt.Sprintf("pre-release build resolution (buildType %q, fbcDigest pins) is not implemented yet; use buildType: ga for now", build.Spec.BuildType), 0)
	}
	if build.Spec.AutomaticUpdates {
		return r.block(ctx, &build, "NotImplemented",
			"automatic updates are not implemented yet; set automaticUpdates: false and request builds explicitly", 0)
	}

	// Resolve the requested version against the GA catalog.
	channels, defaultChannel, err := listGAChannels(ctx, r.Client)
	if err != nil {
		return r.block(ctx, &build, "CatalogUnavailable", err.Error(), 30*time.Second)
	}
	channel, targetCSV, err := resolveGAChannel(build.Spec.Version, channels, defaultChannel)
	if err != nil {
		return r.block(ctx, &build, "NoChannelForVersion", err.Error(), 10*time.Minute)
	}

	switch {
	case build.Status.InstalledCSV == "":
		// Nothing installed yet: the selection follows the channel
		// head until an installation consumes it.
		if build.Status.TargetChannel != channel || build.Status.TargetCSV != targetCSV {
			build.Status.TargetChannel = channel
			build.Status.TargetCSV = targetCSV
			if err := r.Status().Update(ctx, &build); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("resolved GA stream", "version", build.Spec.Version, "channel", channel, "csv", targetCSV)
		}
	case channel != build.Status.TargetChannel:
		// A different channel for a changed request is an explicit
		// update; the update machinery does not exist yet.
		return r.block(ctx, &build, "UpdateNotImplemented",
			fmt.Sprintf("cluster runs %s (channel %s) but version %q resolves to channel %s; version changes on an installed cluster are not implemented yet",
				build.Status.InstalledCSV, build.Status.TargetChannel, build.Spec.Version, channel), 0)
	default:
		// Installed, same channel: retain the installed build even
		// when the channel head moves (automaticUpdates is false by
		// design here). Keep monitoring the installed identity.
		if targetCSV != build.Status.InstalledCSV {
			logger.Info("channel head moved; retaining installed build",
				"installed", build.Status.InstalledCSV, "head", targetCSV)
		}
		targetCSV = build.Status.InstalledCSV
	}

	// Drive the OLM installation to a succeeded CSV. With an installed
	// CSV this verifies its health only — plans for a newer channel
	// head stay unapproved.
	installedCSV, err := ensureGAInstall(ctx, r.Client, channel, targetCSV)
	if err != nil {
		return r.block(ctx, &build, "InstallFailed", err.Error(), 30*time.Second)
	}
	if installedCSV == "" {
		return r.progress(ctx, &build, rhoaiv1alpha1.PhaseInstalling, rhoaiv1alpha1.ConditionInstalling, "OLMInstalling",
			fmt.Sprintf("installing %s from %s (channel %s)", targetCSV, gaCatalogSource, channel), 15*time.Second)
	}
	if build.Status.InstalledCSV != installedCSV {
		build.Status.InstalledCSV = installedCSV
		if err := r.Status().Update(ctx, &build); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("operator installed", "csv", installedCSV)
	}

	// With the operator healthy, ensure the platform has a
	// DataScienceCluster and its inference components are deployed.
	dscReady, err := ensureDataScienceCluster(ctx, r.Client)
	if err != nil {
		return r.block(ctx, &build, "InstallFailed", err.Error(), 30*time.Second)
	}
	if !dscReady {
		return r.progress(ctx, &build, rhoaiv1alpha1.PhaseInstalling, rhoaiv1alpha1.ConditionInstalling, "ComponentsDeploying",
			fmt.Sprintf("%s succeeded; deploying DataScienceCluster components", installedCSV), 15*time.Second)
	}
	crdReady, err := llmInferenceCRDExists(ctx, r.Client)
	if err != nil {
		return r.block(ctx, &build, "InstallFailed", err.Error(), 30*time.Second)
	}
	if !crdReady {
		return r.progress(ctx, &build, rhoaiv1alpha1.PhaseInstalling, rhoaiv1alpha1.ConditionInstalling, "KserveDeploying",
			"DataScienceCluster Ready; waiting for the kserve component to deploy "+llmISvcCRD, 15*time.Second)
	}

	// Ready: record the installed identity.
	build.Status.InstalledVersion = strings.TrimPrefix(installedCSV, gaPackage+".")
	now := metav1.Now()
	build.Status.LastSuccessfulUpdate = &now
	return r.progress(ctx, &build, rhoaiv1alpha1.PhaseReady, rhoaiv1alpha1.ConditionReady, "InstallationHealthy",
		fmt.Sprintf("RHOAI %s healthy (%s, channel %s)", build.Status.InstalledVersion, installedCSV, channel),
		24*time.Hour)
}

// validateSpec enforces the cross-field rules that CRD validation
// cannot express.
func validateSpec(b *rhoaiv1alpha1.RHOAIBuild) error {
	if b.Spec.AutomaticUpdates && b.Spec.FBCDigest != "" {
		return fmt.Errorf("automaticUpdates cannot follow a stream while fbcDigest pins one build")
	}
	if b.Spec.FBCDigest != "" && b.Spec.FBCDigest == b.Spec.BundleDigest {
		return fmt.Errorf("fbcDigest and bundleDigest must differ")
	}
	if b.Spec.BuildType == rhoaiv1alpha1.BuildTypeGA && b.Spec.FBCDigest != "" {
		return fmt.Errorf("fbcDigest applies to pre-release builds; request an exact GA version instead")
	}
	return nil
}

// block sets every progress condition False, Blocked True, records the
// phase, and persists status. Failed validation changes no installation
// resources. The requeue duration separates block kinds: user errors
// (bad spec, unsupported name, unimplemented capability) park until the
// request changes, while world-state blocks (catalog not serving, no
// channel for the version yet, plan conflicts) retry — a young cluster's
// aggregated APIs and a catalog's published versions both move.
func (r *RHOAIBuildReconciler) block(ctx context.Context, b *rhoaiv1alpha1.RHOAIBuild, reason, message string, requeue time.Duration) (ctrl.Result, error) {
	changed := false
	for _, t := range []string{
		rhoaiv1alpha1.ConditionResolving,
		rhoaiv1alpha1.ConditionInstalling,
		rhoaiv1alpha1.ConditionUpdating,
		rhoaiv1alpha1.ConditionReady,
	} {
		changed = meta.SetStatusCondition(&b.Status.Conditions, metav1.Condition{
			Type:               t,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: b.Generation,
		}) || changed
	}
	changed = meta.SetStatusCondition(&b.Status.Conditions, metav1.Condition{
		Type:               rhoaiv1alpha1.ConditionBlocked,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: b.Generation,
	}) || changed
	if b.Status.Phase != rhoaiv1alpha1.PhaseBlocked {
		b.Status.Phase = rhoaiv1alpha1.PhaseBlocked
		changed = true
	}
	if !changed {
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	if err := r.Status().Update(ctx, b); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Eventf(b, nil, corev1.EventTypeWarning, reason, "Reconcile", message)
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// SetupWithManager sets up the controller with the Manager. Besides the
// resource itself, the OLM objects the installation depends on map back
// to the single RHOAIBuild so drift (subscription resolution, plan
// approval state, CSV phase) reconciles without waiting on the periodic
// requeue. The DataScienceCluster is deliberately not watched: its CRD
// does not exist until this controller has installed RHOAI, and a watch
// on an undiscovered GVK cannot start; the installing-phase requeue
// covers its readiness transitions.
func (r *RHOAIBuildReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toDefault := func(_ context.Context, _ client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: "default"}}}
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&rhoaiv1alpha1.RHOAIBuild{}).
		Watches(&operatorsv1alpha1.Subscription{}, handler.EnqueueRequestsFromMapFunc(toDefault)).
		Watches(&operatorsv1alpha1.InstallPlan{}, handler.EnqueueRequestsFromMapFunc(toDefault)).
		Watches(&operatorsv1alpha1.ClusterServiceVersion{}, handler.EnqueueRequestsFromMapFunc(toDefault)).
		Named("rhoaibuild").
		Complete(r)
}
