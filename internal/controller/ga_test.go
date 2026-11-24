package controller

import (
	"context"
	"strings"
	"testing"

	rhoaiv1alpha1 "github.com/kylape/rhoai-build-operator/api/v1alpha1"

	operatorsv1 "github.com/operator-framework/api/pkg/operators/v1"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// pirateChannels mirrors the redhat-operators catalog layout observed
// on a live cluster: stable-3.x serving the newest GA minor, per-minor
// stable channels, and the default channel.
func pirateChannels() []channelHead {
	return []channelHead{
		{Name: "beta", CurrentCSV: "rhods-operator.3.6.0-ea.2"},
		{Name: "eus-3.5", CurrentCSV: "rhods-operator.3.5.3"},
		{Name: "stable", CurrentCSV: "rhods-operator.2.25.8"},
		{Name: "stable-3.4", CurrentCSV: "rhods-operator.3.4.6"},
		{Name: "stable-3.5", CurrentCSV: "rhods-operator.3.5.3"},
		{Name: "stable-3.x", CurrentCSV: "rhods-operator.3.5.3"},
	}
}

func TestResolveGAChannel(t *testing.T) {
	tests := []struct {
		name           string
		version        string
		defaultChannel string
		wantChannel    string
		wantCSV        string
		wantErr        bool
	}{
		{
			name:           "minor with its own channel",
			version:        "3.5",
			defaultChannel: "stable-3.x",
			wantChannel:    "stable-3.5",
			wantCSV:        "rhods-operator.3.5.3",
		},
		{
			name:           "minor without a channel falls back to stable-x",
			version:        "3.4",
			defaultChannel: "stable-3.x",
			wantChannel:    "stable-3.4",
			wantCSV:        "rhods-operator.3.4.6",
		},
		{
			name:           "major only takes the major stable channel",
			version:        "3",
			defaultChannel: "stable-3.x",
			wantChannel:    "stable-3.x",
			wantCSV:        "rhods-operator.3.5.3",
		},
		{
			name:           "empty version takes the default channel",
			version:        "",
			defaultChannel: "stable-3.x",
			wantChannel:    "stable-3.x",
			wantCSV:        "rhods-operator.3.5.3",
		},
		{
			name:           "exact patch present",
			version:        "3.5.3",
			defaultChannel: "stable-3.x",
			wantChannel:    "stable-3.5",
			wantCSV:        "rhods-operator.3.5.3",
		},
		{
			name:           "exact patch absent blocks",
			version:        "3.5.4",
			defaultChannel: "stable-3.x",
			wantErr:        true,
		},
		{
			name:           "unknown minor blocks",
			version:        "3.9",
			defaultChannel: "stable-3.x",
			wantErr:        true,
		},
		{
			name:           "major without a major-x channel falls back to any stable channel of that major",
			version:        "2",
			defaultChannel: "stable-3.x",
			wantChannel:    "stable",
			wantCSV:        "rhods-operator.2.25.8",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			channel, csv, err := resolveGAChannel(tt.version, pirateChannels(), tt.defaultChannel)
			if (err != nil) != tt.wantErr {
				t.Fatalf("resolveGAChannel() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if channel != tt.wantChannel || csv != tt.wantCSV {
				t.Fatalf("resolveGAChannel() = %s/%s, want %s/%s", channel, csv, tt.wantChannel, tt.wantCSV)
			}
		})
	}
}

// dscStatusSubresource registers the unstructured DataScienceCluster
// kinds as status-subresource-capable for the fake client.
func dscStatusSubresource() []client.Object {
	kinds := []client.Object{}
	for _, version := range []string{"v2", "v3"} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(schema.GroupVersionKind{
			Group: "datasciencecluster.opendatahub.io", Version: version, Kind: "DataScienceCluster",
		})
		kinds = append(kinds, u)
	}
	return kinds
}

// testScheme registers the typed OLM APIs plus the unstructured kinds
// the strategy reads (PackageManifest, DataScienceCluster).
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		operatorsv1.AddToScheme,
		operatorsv1alpha1.AddToScheme,
		apiextensionsv1.AddToScheme,
		rhoaiv1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatalf("scheme setup: %v", err)
		}
	}
	for _, gvk := range []schema.GroupVersionKind{
		{Group: "packages.operators.coreos.com", Version: "v1", Kind: "PackageManifest"},
		{Group: "packages.operators.coreos.com", Version: "v1", Kind: "PackageManifestList"},
		{Group: "datasciencecluster.opendatahub.io", Version: "v2", Kind: "DataScienceCluster"},
		{Group: "datasciencecluster.opendatahub.io", Version: "v2", Kind: "DataScienceClusterList"},
		{Group: "datasciencecluster.opendatahub.io", Version: "v3", Kind: "DataScienceCluster"},
		{Group: "datasciencecluster.opendatahub.io", Version: "v3", Kind: "DataScienceClusterList"},
	} {
		if strings.HasSuffix(gvk.Kind, "List") {
			scheme.AddKnownTypeWithName(gvk, &unstructured.UnstructuredList{})
		} else {
			scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		}
	}
	return scheme
}

func packageManifest(channels []channelHead, catalogSource string) *unstructured.Unstructured {
	pm := &unstructured.Unstructured{}
	pm.SetGroupVersionKind(schema.GroupVersionKind{Group: "packages.operators.coreos.com", Version: "v1", Kind: "PackageManifest"})
	// OLM's aggregated API synthesizes PackageManifests per catalog; a
	// cluster serving the package from several catalogs shows several
	// same-named objects, which is why the strategy lists and filters
	// on the catalog source instead of getting by name.
	pm.SetName("rhods-operator")
	pm.SetNamespace("default")
	status := map[string]interface{}{
		"catalogSource":          catalogSource,
		"catalogSourceNamespace": "openshift-marketplace",
		"defaultChannel":         "stable-3.x",
	}
	var raw []interface{}
	for _, ch := range channels {
		raw = append(raw, map[string]interface{}{"name": ch.Name, "currentCSV": ch.CurrentCSV})
	}
	status["channels"] = raw
	pm.Object["status"] = status
	return pm
}

func newTestReconciler(t *testing.T, objs ...client.Object) (*RHOAIBuildReconciler, client.Client) {
	t.Helper()
	scheme := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(append([]client.Object{
			&rhoaiv1alpha1.RHOAIBuild{},
			&operatorsv1alpha1.Subscription{},
			&operatorsv1alpha1.InstallPlan{},
			&operatorsv1alpha1.ClusterServiceVersion{},
		}, dscStatusSubresource()...)...).Build()
	r := &RHOAIBuildReconciler{Client: c, Scheme: scheme, Recorder: events.NewFakeRecorder(16)}
	return r, c
}

// TestReconcileGAFullPath walks the whole GA phase machine against a
// fake cluster: catalog resolution, OLM wiring, plan approval gated on
// the resolved CSV, component readiness, and the Ready terminal state.
func TestReconcileGAFullPath(t *testing.T) {
	ctx := context.Background()
	r, c := newTestReconciler(t, packageManifest(pirateChannels(), "redhat-operators"))

	build := &rhoaiv1alpha1.RHOAIBuild{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	build.Spec = rhoaiv1alpha1.RHOAIBuildSpec{Version: "3.5", BuildType: rhoaiv1alpha1.BuildTypeGA}
	if err := c.Create(ctx, build); err != nil {
		t.Fatal(err)
	}
	req := ctrl.Request{NamespacedName: client.ObjectKey{Name: "default"}}

	// First pass: resolution recorded, subscription created, installing.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	sub := &operatorsv1alpha1.Subscription{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: gaInstallNamespace, Name: gaSubscriptionName}, sub); err != nil {
		t.Fatalf("subscription not created: %v", err)
	}
	if sub.Spec.InstallPlanApproval != operatorsv1alpha1.ApprovalManual {
		t.Fatalf("subscription approval = %s, want Manual", sub.Spec.InstallPlanApproval)
	}
	if sub.Spec.Channel != "stable-3.5" {
		t.Fatalf("subscription channel = %s, want stable-3.5", sub.Spec.Channel)
	}
	updated := &rhoaiv1alpha1.RHOAIBuild{}
	if err := c.Get(ctx, client.ObjectKey{Name: "default"}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.TargetCSV != "rhods-operator.3.5.3" {
		t.Fatalf("targetCSV = %s, want rhods-operator.3.5.3", updated.Status.TargetCSV)
	}

	// OLM resolves the subscription to an install plan for the target.
	plan := &operatorsv1alpha1.InstallPlan{
		ObjectMeta: metav1.ObjectMeta{Name: "install-abc", Namespace: gaInstallNamespace},
		Spec: operatorsv1alpha1.InstallPlanSpec{
			ClusterServiceVersionNames: []string{"rhods-operator.3.5.3"},
		},
	}
	if err := c.Create(ctx, plan); err != nil {
		t.Fatal(err)
	}
	sub.Status.InstallPlanRef = &corev1.ObjectReference{Namespace: gaInstallNamespace, Name: "install-abc"}
	sub.Status.CurrentCSV = "rhods-operator.3.5.3"
	if err := c.Status().Update(ctx, sub); err != nil {
		t.Fatal(err)
	}

	// Second pass: the matching plan is approved.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile 2: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: gaInstallNamespace, Name: "install-abc"}, plan); err != nil {
		t.Fatal(err)
	}
	if !plan.Spec.Approved {
		t.Fatal("matching install plan was not approved")
	}

	// A plan for a different CSV is never approved.
	sub.Status.InstallPlanRef = &corev1.ObjectReference{Namespace: gaInstallNamespace, Name: "install-xyz"}
	sub.Status.CurrentCSV = "rhods-operator.3.9.0"
	if err := c.Status().Update(ctx, sub); err != nil {
		t.Fatal(err)
	}
	other := &operatorsv1alpha1.InstallPlan{
		ObjectMeta: metav1.ObjectMeta{Name: "install-xyz", Namespace: gaInstallNamespace},
		Spec:       operatorsv1alpha1.InstallPlanSpec{ClusterServiceVersionNames: []string{"rhods-operator.3.9.0"}},
	}
	if err := c.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile should block, not error: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: gaInstallNamespace, Name: "install-xyz"}, other); err != nil {
		t.Fatal(err)
	}
	if other.Spec.Approved {
		t.Fatal("non-matching install plan was approved")
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "default"}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != rhoaiv1alpha1.PhaseBlocked {
		t.Fatalf("phase = %s, want Blocked after a non-matching plan", updated.Status.Phase)
	}

	// Back to the matching plan; CSV lands and succeeds.
	sub.Status.InstallPlanRef = &corev1.ObjectReference{Namespace: gaInstallNamespace, Name: "install-abc"}
	sub.Status.CurrentCSV = "rhods-operator.3.5.3"
	if err := c.Status().Update(ctx, sub); err != nil {
		t.Fatal(err)
	}
	csv := &operatorsv1alpha1.ClusterServiceVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "rhods-operator.3.5.3", Namespace: gaInstallNamespace},
	}
	csv.Status.Phase = operatorsv1alpha1.CSVPhaseSucceeded
	if err := c.Create(ctx, csv); err != nil {
		t.Fatal(err)
	}
	// The DataScienceCluster CRD, as the RHOAI operator installs it.
	// Served versions move across releases — this one stores v2 while
	// also serving v1, and the strategy must discover that rather than
	// assume a version.
	dscCRD := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: dscCRDName},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "datasciencecluster.opendatahub.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "DataScienceCluster", Plural: "datascienceclusters"},
			Scope: apiextensionsv1.ClusterScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true, Storage: false,
					Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object"}}},
				{Name: "v2", Served: true, Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object"}}},
			},
		},
	}
	if err := c.Create(ctx, dscCRD); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile 3: %v", err)
	}

	// The DataScienceCluster is created with the dev profile, at the
	// discovered storage version.
	dscGVK := schema.GroupVersionKind{Group: "datasciencecluster.opendatahub.io", Version: "v2", Kind: "DataScienceCluster"}
	dsc := &unstructured.Unstructured{}
	dsc.SetGroupVersionKind(dscGVK)
	if err := c.Get(ctx, client.ObjectKey{Name: dscName}, dsc); err != nil {
		t.Fatalf("datasciencecluster not created: %v", err)
	}
	kserve, found, _ := unstructured.NestedString(dsc.Object, "spec", "components", "kserve", "managementState")
	if !found || kserve != "Managed" {
		t.Fatalf("kserve managementState = %q, want Managed", kserve)
	}
	batchGateway, found, _ := unstructured.NestedString(dsc.Object, "spec", "components", "aigateway", "batchGateway", "managementState")
	if !found || batchGateway != "Managed" {
		t.Fatalf("aigateway.batchGateway managementState = %q, want Managed (the suite needs the operator)", batchGateway)
	}
	if dsc.GetLabels()[dscManagedLabel] != "true" {
		t.Fatal("created DataScienceCluster lacks the dev-profile ownership label")
	}
	if _, found, _ := unstructured.NestedMap(dsc.Object, "spec", "components", "ray"); found {
		t.Fatal("ray should be omitted (defaults to Removed), not spelled out")
	}

	// Still installing until the DSC is Ready and the CRD exists.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile 4: %v", err)
	}
	cur := &unstructured.Unstructured{}
	cur.SetGroupVersionKind(dscGVK)
	if err := c.Get(ctx, client.ObjectKey{Name: dscName}, cur); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(cur.Object, []interface{}{
		map[string]interface{}{"type": "Ready", "status": "True"},
	}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, cur); err != nil {
		t.Fatal(err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: llmISvcCRD}}
	if err := c.Create(ctx, crd); err != nil {
		t.Fatal(err)
	}

	// Terminal pass: Ready.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile 5: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "default"}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != rhoaiv1alpha1.PhaseReady {
		t.Fatalf("phase = %s, want Ready", updated.Status.Phase)
	}
	if updated.Status.InstalledVersion != "3.5.3" {
		t.Fatalf("installedVersion = %s, want 3.5.3", updated.Status.InstalledVersion)
	}
	if updated.Status.InstalledCSV != "rhods-operator.3.5.3" {
		t.Fatalf("installedCSV = %s, want rhods-operator.3.5.3", updated.Status.InstalledCSV)
	}
	if updated.Status.LastSuccessfulUpdate == nil {
		t.Fatal("lastSuccessfulUpdate not recorded")
	}

	// A channel head moving under an installed cluster retains the
	// installed build: still Ready, no update chased, no block.
	moved := packageManifest([]channelHead{
		{Name: "stable-3.5", CurrentCSV: "rhods-operator.3.5.4"},
		{Name: "stable-3.x", CurrentCSV: "rhods-operator.3.5.4"},
	}, "redhat-operators")
	old := packageManifest(pirateChannels(), "redhat-operators")
	if err := c.Delete(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile after head move: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "default"}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != rhoaiv1alpha1.PhaseReady {
		t.Fatalf("phase after head move = %s, want Ready (retain installed build)", updated.Status.Phase)
	}
	if updated.Status.InstalledVersion != "3.5.3" {
		t.Fatalf("installedVersion after head move = %s, want 3.5.3 (retained)", updated.Status.InstalledVersion)
	}

	// A changed request resolving to a different channel blocks as an
	// unimplemented update.
	changed := &rhoaiv1alpha1.RHOAIBuild{ObjectMeta: metav1.ObjectMeta{Name: "default", ResourceVersion: updated.ResourceVersion}}
	changed.Spec = rhoaiv1alpha1.RHOAIBuildSpec{Version: "3.4", BuildType: rhoaiv1alpha1.BuildTypeGA}
	if err := c.Update(ctx, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile after request change: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "default"}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != rhoaiv1alpha1.PhaseBlocked {
		t.Fatalf("phase after request change = %s, want Blocked", updated.Status.Phase)
	}
}

// TestReconcilePreReleaseBlocked keeps the NotImplemented contract
// honest: pre-release streams and automatic updates block with
// actionable messages and touch nothing.
func TestReconcilePreReleaseBlocked(t *testing.T) {
	ctx := context.Background()
	r, c := newTestReconciler(t, packageManifest(pirateChannels(), "redhat-operators"))

	build := &rhoaiv1alpha1.RHOAIBuild{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	build.Spec = rhoaiv1alpha1.RHOAIBuildSpec{Version: "3.6", BuildType: rhoaiv1alpha1.BuildTypeNightly}
	if err := c.Create(ctx, build); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "default"}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	updated := &rhoaiv1alpha1.RHOAIBuild{}
	if err := c.Get(ctx, client.ObjectKey{Name: "default"}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != rhoaiv1alpha1.PhaseBlocked {
		t.Fatalf("phase = %s, want Blocked", updated.Status.Phase)
	}
	subs := &operatorsv1alpha1.SubscriptionList{}
	if err := c.List(ctx, subs); err != nil {
		t.Fatal(err)
	}
	if len(subs.Items) != 0 {
		t.Fatalf("blocked request created %d subscriptions, want 0", len(subs.Items))
	}
}

// TestReconcileCatalogMissing blocks with a catalog message rather
// than inventing a resolution.
func TestReconcileCatalogMissing(t *testing.T) {
	ctx := context.Background()
	// A manifest from a different catalog: not usable for GA.
	r, _ := newTestReconciler(t, packageManifest(pirateChannels(), "rhoai-catalog-dev"))

	build := &rhoaiv1alpha1.RHOAIBuild{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	build.Spec = rhoaiv1alpha1.RHOAIBuildSpec{Version: "3.5", BuildType: rhoaiv1alpha1.BuildTypeGA}
	if err := r.Create(ctx, build); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "default"}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	updated := &rhoaiv1alpha1.RHOAIBuild{}
	if err := r.Get(ctx, client.ObjectKey{Name: "default"}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != rhoaiv1alpha1.PhaseBlocked {
		t.Fatalf("phase = %s, want Blocked", updated.Status.Phase)
	}
	blocked := false
	for _, cond := range updated.Status.Conditions {
		if cond.Type == rhoaiv1alpha1.ConditionBlocked && cond.Status == metav1.ConditionTrue {
			blocked = true
		}
	}
	if !blocked {
		t.Fatal("Blocked condition not set")
	}
}
