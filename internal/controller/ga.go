package controller

// GA install strategy: delegate to the standard redhat-operators
// catalog, where a Manual-approval Subscription is the whole install.
// The controller resolves the requested version to a channel and CSV
// through the catalog's PackageManifest, drives the InstallPlan, and
// then ensures a DataScienceCluster exists so the platform actually
// deploys its components.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	rhoaiv1alpha1 "github.com/kylape/rhoai-build-operator/api/v1alpha1"

	operatorsv1 "github.com/operator-framework/api/pkg/operators/v1"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// The GA catalog is the marketplace one every OpenShift ships.
	gaCatalogSource          = "redhat-operators"
	gaCatalogSourceNamespace = "openshift-marketplace"

	// The RHOAI operator package in that catalog.
	gaPackage = "rhods-operator"

	// OLM objects this strategy owns, all in one namespace.
	gaInstallNamespace  = "redhat-ods-operator"
	gaOperatorGroupName = "rhods-operators"
	gaSubscriptionName  = "rhods-operator"

	// The DataScienceCluster the strategy ensures when none exists.
	dscKind = "DataScienceCluster"
	dscName = "default-dsc"

	// The concrete artifact an inference e2e suite waits for; the
	// kserve component deploys it.
	llmISvcCRD = "llminferenceservices.serving.kserve.io"
)

// channelHead is one entry of a PackageManifest's channel list.
type channelHead struct {
	Name       string
	CurrentCSV string
}

// resolveGAChannel maps a requested version to a catalog channel and
// its head CSV. Version forms, against the redhat-operators channel
// layout (stable-3.x, stable-3.6, eus-3.5, ...):
//
//   - "" or a bare major ("3"): the default stable channel for the
//     major line, preferring `stable-<major>.x`
//   - a minor ("3.6"): `stable-3.6` when present, else `stable-3.x`
//     with a head matching the minor
//   - an exact patch ("3.6.2"): any stable channel whose head is
//     exactly that CSV
//
// Anything else blocks with an actionable error rather than guessing.
func resolveGAChannel(version string, channels []channelHead, defaultChannel string) (string, string, error) {
	byName := map[string]channelHead{}
	names := make([]string, 0, len(channels))
	for _, ch := range channels {
		byName[ch.Name] = ch
		names = append(names, ch.Name)
	}
	sort.Strings(names)

	head := func(name string) (string, string, bool) {
		ch, ok := byName[name]
		return ch.Name, ch.CurrentCSV, ok
	}
	isStable := func(name string) bool { return strings.HasPrefix(name, "stable") }

	var major string
	if i := strings.Index(version, "."); i >= 0 {
		major = version[:i]
	} else {
		major = version
	}

	// Exact patch: the head CSV pins the build; any stable channel works.
	if strings.Count(version, ".") >= 2 {
		want := gaPackage + "." + version
		for _, name := range names {
			if !isStable(name) {
				continue
			}
			if ch := byName[name]; ch.CurrentCSV == want {
				return ch.Name, ch.CurrentCSV, nil
			}
		}
		return "", "", fmt.Errorf("no stable channel in %s serves %s exactly (channels: %s); request the minor version instead, or a different patch",
			gaCatalogSource, want, strings.Join(names, ", "))
	}

	// Major or minor: prefer the specific stable channel, then the
	// major's stable-x channel, validating the head's minor.
	wantMinor := func(name, csv string) bool {
		if version == "" {
			return true // no constraint: any channel head
		}
		prefix := gaPackage + "." + major + "."
		if !strings.HasPrefix(csv, prefix) {
			return false
		}
		if version == major || strings.Count(version, ".") == 0 {
			return true // major only: any minor in the line
		}
		rest := strings.TrimPrefix(csv, prefix)
		minor := rest
		if i := strings.Index(rest, "."); i >= 0 {
			minor = rest[:i]
		}
		return minor == strings.TrimPrefix(version, major+".")
	}

	candidates := []string{"stable-" + version}
	if strings.Count(version, ".") == 0 {
		candidates = []string{"stable-" + version + ".x"}
	}
	for _, name := range candidates {
		if n, csv, ok := head(name); ok && isStable(n) && wantMinor(n, csv) {
			return n, csv, nil
		}
	}
	// An unconstrained request takes the catalog's default channel.
	if version == "" {
		if n, csv, ok := head(defaultChannel); ok {
			return n, csv, nil
		}
	}
	// Fall back to any stable channel serving the requested minor.
	for _, name := range names {
		if !isStable(name) {
			continue
		}
		if csv := byName[name].CurrentCSV; wantMinor(name, csv) {
			return name, csv, nil
		}
	}
	if version == major {
		if n, csv, ok := head(defaultChannel); ok && wantMinor(n, csv) {
			return n, csv, nil
		}
	}
	return "", "", fmt.Errorf("no channel in %s currently serves RHOAI %s (default channel %q; channels: %s)",
		gaCatalogSource, version, defaultChannel, strings.Join(names, ", "))
}

// listGAChannels reads the rhods-operator PackageManifest published by
// the redhat-operators catalog. PackageManifests are served by OLM's
// aggregated API under packages.operators.coreos.com, and their names
// are not unique across catalogs, so match on the catalog source
// rather than the name.
func listGAChannels(ctx context.Context, c client.Client) ([]channelHead, string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "packages.operators.coreos.com", Version: "v1", Kind: "PackageManifestList",
	})
	if err := c.List(ctx, list); err != nil {
		return nil, "", fmt.Errorf("list packagemanifests: %w", err)
	}
	for i := range list.Items {
		pm := &list.Items[i]
		src, _, _ := unstructured.NestedString(pm.Object, "status", "catalogSource")
		srcNS, _, _ := unstructured.NestedString(pm.Object, "status", "catalogSourceNamespace")
		name, _, _ := unstructured.NestedString(pm.Object, "metadata", "name")
		if src != gaCatalogSource || srcNS != gaCatalogSourceNamespace || name != gaPackage {
			continue
		}
		defaultChannel, _, _ := unstructured.NestedString(pm.Object, "status", "defaultChannel")
		raw, _, _ := unstructured.NestedSlice(pm.Object, "status", "channels")
		heads := make([]channelHead, 0, len(raw))
		for _, r := range raw {
			m, ok := r.(map[string]interface{})
			if !ok {
				continue
			}
			name, _, _ := unstructured.NestedString(m, "name")
			csv, _, _ := unstructured.NestedString(m, "currentCSV")
			if name != "" && csv != "" {
				heads = append(heads, channelHead{Name: name, CurrentCSV: csv})
			}
		}
		if len(heads) == 0 {
			return nil, "", fmt.Errorf("packagemanifest %s from %s lists no channels", gaPackage, gaCatalogSource)
		}
		return heads, defaultChannel, nil
	}
	return nil, "", fmt.Errorf("no packagemanifest %s from %s/%s found; is the marketplace catalog serving?", gaPackage, gaCatalogSourceNamespace, gaCatalogSource)
}

// ensureGAInstall drives the OLM wiring: namespace, OperatorGroup,
// Manual-approval Subscription, and approval of the InstallPlan that
// installs the resolved target CSV — never a plan for a newer channel
// head. When the target CSV is already installed and healthy it
// returns immediately, so a moving channel head (retain semantics,
// automaticUpdates false) never reaches plan approval. It returns the
// installed CSV name once that CSV has phase Succeeded, empty string
// while installation is still in flight.
func ensureGAInstall(ctx context.Context, c client.Client, channel, targetCSV string) (string, error) {
	logger := log.FromContext(ctx)

	// Installed and healthy? Nothing to drive.
	csv := &operatorsv1alpha1.ClusterServiceVersion{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: gaInstallNamespace, Name: targetCSV}, csv); err == nil {
		if csv.Status.Phase == operatorsv1alpha1.CSVPhaseSucceeded {
			return targetCSV, nil
		}
		logger.Info("csv not yet succeeded", "csv", targetCSV, "phase", csv.Status.Phase, "reason", csv.Status.Reason, "message", csv.Status.Message)
		return "", nil
	} else if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("get csv %s: %w", targetCSV, err)
	}

	// Namespace: RHOAI's conventional home.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gaInstallNamespace}}
	if err := c.Get(ctx, client.ObjectKey{Name: gaInstallNamespace}, ns); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("get namespace %s: %w", gaInstallNamespace, err)
		}
		if err := c.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("create namespace %s: %w", gaInstallNamespace, err)
		}
	}

	// OperatorGroup: only if the namespace has none; an existing group
	// owns the namespace's install semantics.
	ogList := &operatorsv1.OperatorGroupList{}
	if err := c.List(ctx, ogList, client.InNamespace(gaInstallNamespace)); err != nil {
		return "", fmt.Errorf("list operatorgroups: %w", err)
	}
	if len(ogList.Items) == 0 {
		og := &operatorsv1.OperatorGroup{
			ObjectMeta: metav1.ObjectMeta{Name: gaOperatorGroupName, Namespace: gaInstallNamespace},
		}
		if err := c.Create(ctx, og); err != nil && !apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("create operatorgroup: %w", err)
		}
	}

	// Subscription: Manual approval so only the resolved plan lands.
	sub := &operatorsv1alpha1.Subscription{
		ObjectMeta: metav1.ObjectMeta{Name: gaSubscriptionName, Namespace: gaInstallNamespace},
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(sub), sub); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("get subscription: %w", err)
		}
		sub.Spec = &operatorsv1alpha1.SubscriptionSpec{
			Channel:               channel,
			Package:               gaPackage,
			InstallPlanApproval:   operatorsv1alpha1.ApprovalManual,
			CatalogSource:         gaCatalogSource,
			CatalogSourceNamespace: gaCatalogSourceNamespace,
		}
		if err := c.Create(ctx, sub); err != nil {
			return "", fmt.Errorf("create subscription: %w", err)
		}
		return "", nil
	}
	if sub.Spec == nil || sub.Spec.Channel != channel || sub.Spec.InstallPlanApproval != operatorsv1alpha1.ApprovalManual {
		if sub.Spec == nil {
			sub.Spec = &operatorsv1alpha1.SubscriptionSpec{}
		}
		sub.Spec.Channel = channel
		sub.Spec.Package = gaPackage
		sub.Spec.InstallPlanApproval = operatorsv1alpha1.ApprovalManual
		sub.Spec.CatalogSource = gaCatalogSource
		sub.Spec.CatalogSourceNamespace = gaCatalogSourceNamespace
		if err := c.Update(ctx, sub); err != nil {
			return "", fmt.Errorf("update subscription: %w", err)
		}
		return "", nil
	}

	// Wait for OLM to resolve the subscription to an InstallPlan.
	if sub.Status.InstallPlanRef == nil {
		logger.Info("waiting for subscription resolution", "namespace", gaInstallNamespace, "subscription", gaSubscriptionName)
		return "", nil
	}

	// Approve the plan only when it installs the resolved target; a
	// plan for a newer channel head stays unapproved.
	plan := &operatorsv1alpha1.InstallPlan{}
	if err := c.Get(ctx, client.ObjectKey{
		Namespace: sub.Status.InstallPlanRef.Namespace,
		Name:      sub.Status.InstallPlanRef.Name,
	}, plan); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("get installplan: %w", err)
	}
	if plan.Spec.ClusterServiceVersionNames == nil || !contains(plan.Spec.ClusterServiceVersionNames, targetCSV) {
		return "", fmt.Errorf("installplan %s does not install resolved CSV %s (installs %v); not approving",
			plan.Name, targetCSV, plan.Spec.ClusterServiceVersionNames)
	}
	if !plan.Spec.Approved {
		plan.Spec.Approved = true
		if err := c.Update(ctx, plan); err != nil {
			return "", fmt.Errorf("approve installplan: %w", err)
		}
		logger.Info("approved installplan", "installplan", plan.Name, "csv", targetCSV)
	}

	// The CSV appears once the plan runs; loop back through the top.
	return "", nil
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

// dscCRDName is the CRD the RHOAI operator installs for
// DataScienceClusters; its served versions move across RHOAI releases
// (3.5 serves v1/v2, 3.6 serves v3), so the strategy discovers the
// storage version instead of hardcoding one.
const dscCRDName = "datascienceclusters.datasciencecluster.opendatahub.io"

// dscGroupVersion reads the DataScienceCluster CRD and returns its
// storage version's GroupVersion.
func dscGroupVersion(ctx context.Context, c client.Client) (schema.GroupVersion, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := c.Get(ctx, client.ObjectKey{Name: dscCRDName}, crd); err != nil {
		return schema.GroupVersion{}, fmt.Errorf("get crd %s: %w", dscCRDName, err)
	}
	if len(crd.Spec.Versions) == 0 {
		return schema.GroupVersion{}, fmt.Errorf("crd %s serves no versions", dscCRDName)
	}
	version := crd.Spec.Versions[0]
	for _, v := range crd.Spec.Versions {
		if v.Storage {
			version = v
			break
		}
	}
	return schema.GroupVersion{Group: crd.Spec.Group, Version: version.Name}, nil
}

// newDevDataScienceCluster is the unstructured shape the strategy
// ensures. The component selection is the inference dev profile:
// kserve and the aigateway module on, everything else off. Omitted
// components default to Removed and kserve's subfields default
// correctly (Headless services, NIM integration on), so the minimal
// spec is portable across the DSC API versions different RHOAI
// releases serve. The batch-gateway OPERATOR is part of the platform
// (aigateway.batchGateway); the suite deploys only gateway instances
// from its manifests.
func newDevDataScienceCluster(gv schema.GroupVersion) *unstructured.Unstructured {
	dsc := &unstructured.Unstructured{}
	dsc.SetGroupVersionKind(gv.WithKind(dscKind))
	dsc.SetName(dscName)
	dsc.SetLabels(map[string]string{
		"app.kubernetes.io/name":          "datasciencecluster",
		dscManagedLabel:                   "true",
	})
	dsc.Object["spec"] = map[string]interface{}{
		"components": map[string]interface{}{
			"kserve": map[string]interface{}{"managementState": "Managed"},
			"aigateway": map[string]interface{}{
				"managementState": "Managed",
				"batchGateway":    map[string]interface{}{"managementState": "Managed"},
			},
		},
	}
	return dsc
}

// dscManagedLabel marks the DataScienceCluster this strategy created,
// distinguishing it from one managed by other automation: a labeled
// cluster is converged to the dev profile, an unlabeled one is left
// entirely alone.
const dscManagedLabel = "dev.rhoai.openshift.io/dev-profile"

// ensureDataScienceCluster converges a labeled (or creates a)
// dev-profile DataScienceCluster, and reports whether one is Ready.
// An existing DataScienceCluster without the label is left alone: it
// may be managed by other automation with opinions about components.
func ensureDataScienceCluster(ctx context.Context, c client.Client) (bool, error) {
	logger := log.FromContext(ctx)
	gv, err := dscGroupVersion(ctx, c)
	if err != nil {
		return false, err
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gv.WithKind("DataScienceClusterList"))
	if err := c.List(ctx, list); err != nil {
		return false, fmt.Errorf("list datascienceclusters: %w", err)
	}
	var current *unstructured.Unstructured
	for i := range list.Items {
		if current == nil || list.Items[i].GetName() == dscName {
			current = &list.Items[i]
		}
	}
	if current == nil {
		dsc := newDevDataScienceCluster(gv)
		if err := c.Create(ctx, dsc); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, fmt.Errorf("create datasciencecluster: %w", err)
		}
		logger.Info("created dev-profile DataScienceCluster", "name", dscName, "version", gv.Version)
		return false, nil
	}
	if current.GetLabels()[dscManagedLabel] == "true" {
		// Converge only the profile's leaf fields. The RHOAI operator
		// defaults sibling fields (nim, service configs, ...), so a
		// whole-spec comparison would fight it forever.
		profile := []struct {
			field []string
			want  string
		}{
			{[]string{"spec", "components", "kserve", "managementState"}, "Managed"},
			{[]string{"spec", "components", "aigateway", "managementState"}, "Managed"},
			{[]string{"spec", "components", "aigateway", "batchGateway", "managementState"}, "Managed"},
		}
		changed := false
		for _, p := range profile {
			if got, _, _ := unstructured.NestedString(current.Object, p.field...); got != p.want {
				if err := unstructured.SetNestedField(current.Object, p.want, p.field...); err != nil {
					return false, fmt.Errorf("set %s: %w", strings.Join(p.field, "."), err)
				}
				changed = true
			}
		}
		if changed {
			if err := c.Update(ctx, current); err != nil {
				return false, fmt.Errorf("update dev-profile datasciencecluster: %w", err)
			}
			logger.Info("converged dev-profile DataScienceCluster", "name", current.GetName())
			return false, nil
		}
	}
	for _, raw := range conditionsOf(current) {
		if raw["type"] == "Ready" && raw["status"] == "True" {
			return true, nil
		}
	}
	logger.Info("waiting for DataScienceCluster readiness", "name", current.GetName())
	return false, nil
}

func conditionsOf(u *unstructured.Unstructured) []map[string]interface{} {
	raw, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	out := make([]map[string]interface{}, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]interface{}); ok {
			out = append(out, m)
		}
	}
	return out
}

// llmInferenceCRDExists checks for the artifact inference suites wait
// on: the llminferenceservices CRD deployed by the kserve component.
func llmInferenceCRDExists(ctx context.Context, c client.Client) (bool, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := c.Get(ctx, client.ObjectKey{Name: llmISvcCRD}, crd); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get crd %s: %w", llmISvcCRD, err)
	}
	return true, nil
}

// progress records one condition at True plus the phase, persists
// status, and asks for a requeue. It is the in-flight counterpart of
// block: the request is proceeding, and the message says where it is.
func (r *RHOAIBuildReconciler) progress(ctx context.Context, b *rhoaiv1alpha1.RHOAIBuild, phase, condType, reason, message string, requeue time.Duration) (ctrl.Result, error) {
	meta.SetStatusCondition(&b.Status.Conditions, metav1.Condition{
		Type: condType, Status: metav1.ConditionTrue, Reason: reason, Message: message, ObservedGeneration: b.Generation,
	})
	changed := b.Status.Phase != phase
	b.Status.Phase = phase
	if changed {
		if err := r.Status().Update(ctx, b); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(b, nil, corev1.EventTypeNormal, reason, "Reconcile", message)
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}
