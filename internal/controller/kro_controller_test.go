/*
Copyright 2025.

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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	spruntime "github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"

	apiv1alpha1 "github.com/openmcp-project/service-provider-kro/api/v1alpha1"
)

const (
	testKroName      = "mcp-01"
	testKroNamespace = "tenant"
	testKroVersion   = "0.9.3"
)

func TestResourceStatus(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		wantPhase  apiv1alpha1.InstancePhase
		wantMsg    string
	}{
		{
			name:       "no conditions",
			conditions: nil,
			wantPhase:  apiv1alpha1.Progressing,
			wantMsg:    "",
		},
		{
			name: "ready true",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionTrue,
					Message: "stored artifact for revision abc123",
				},
			},
			wantPhase: apiv1alpha1.Ready,
			wantMsg:   "",
		},
		{
			name: "ready false carries message",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionFalse,
					Message: "install retries exhausted",
				},
			},
			wantPhase: apiv1alpha1.Progressing,
			wantMsg:   "install retries exhausted",
		},
		{
			name: "ready unknown carries message",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionUnknown,
					Message: "reconciliation in progress",
				},
			},
			wantPhase: apiv1alpha1.Progressing,
			wantMsg:   "reconciliation in progress",
		},
		{
			name: "ready missing among other conditions",
			conditions: []metav1.Condition{
				{
					Type:   meta.StalledCondition,
					Status: metav1.ConditionFalse,
				},
			},
			wantPhase: apiv1alpha1.Progressing,
			wantMsg:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			phase, msg := resourceStatus(tc.conditions)
			if phase != tc.wantPhase {
				t.Errorf("phase: got %q, want %q", phase, tc.wantPhase)
			}
			if msg != tc.wantMsg {
				t.Errorf("message: got %q, want %q", msg, tc.wantMsg)
			}
		})
	}
}

func TestCreateOciRepository_SecretRefs(t *testing.T) {
	tests := []struct {
		name            string
		chartPullSecret string
		wantSecretRef   string
	}{
		{
			name:          "no secret configured",
			wantSecretRef: "",
		},
		{
			name:            "chart pull secret wires secretRef",
			chartPullSecret: "my-pull",
			wantSecretRef:   "my-pull",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			version := apiv1alpha1.KroVersion{
				Version:         "v1.2.3",
				ChartVersion:    "1.2.3",
				ChartURL:        ptr.To("oci://registry.k8s.io/kro/charts/kro"),
				ChartPullSecret: tc.chartPullSecret,
			}
			repo := createOciRepository(version, testKroNamespace)

			// The chart tag comes from ChartVersion, not from the tenant facing Version.
			assert.Equal(t, "1.2.3", repo.Spec.Reference.Tag)

			if tc.wantSecretRef == "" {
				assert.Nil(t, repo.Spec.SecretRef)
			} else {
				require.NotNil(t, repo.Spec.SecretRef)
				assert.Equal(t, tc.wantSecretRef, repo.Spec.SecretRef.Name)
			}
		})
	}
}

func TestCreateOrUpdate_UnknownVersion(t *testing.T) {
	obj := &apiv1alpha1.Kro{
		ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
		Spec:       apiv1alpha1.KroSpec{Version: "9.9.9"},
	}
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.KroVersion{{Version: testKroVersion, ChartVersion: testKroVersion}},
		},
	}
	r := &KroReconciler{}

	res, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{})
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.Equal(t, spruntime.StatusPhaseProgressing, obj.Status.Phase)

	// The phase cannot express this, so the Ready condition has to carry it: not ready,
	// reason ReconcileError, and a message naming the versions on offer.
	cond := apimeta.FindStatusCondition(obj.Status.Conditions, spruntime.ServiceProviderConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, conditionReasonError, cond.Reason)
	assert.Contains(t, cond.Message, `"9.9.9"`)
	assert.Contains(t, cond.Message, "available versions are: 0.9.3")
}

func TestCreateOrUpdate_LockedRBACMode(t *testing.T) {
	obj := &apiv1alpha1.Kro{
		ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
		Spec:       apiv1alpha1.KroSpec{Version: testKroVersion, RBACMode: apiv1alpha1.RBACModeUnrestricted},
	}
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.KroVersion{{
				Version:      testKroVersion,
				ChartVersion: testKroVersion,
				HelmValues:   &apiextensionsv1.JSON{Raw: []byte(rbacAggregationValues)},
				LockRBACMode: true,
			}},
		},
	}
	r := &KroReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", fakePlatformClient(t))}

	res, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{})
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.Equal(t, spruntime.StatusPhaseProgressing, obj.Status.Phase)

	cond := apimeta.FindStatusCondition(obj.Status.Conditions, spruntime.ServiceProviderConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, conditionReasonError, cond.Reason)
	assert.Contains(t, cond.Message, `requested "unrestricted", the provider config enforces "aggregation"`)
}

// TestCreateOrUpdate_DefaultRBACMode verifies that an instance without a requested or configured
// rbac mode gets aggregation, unless its HelmRelease was created while the default was unrestricted.
// Each case reconciles once per requested mode, so it also covers removing spec.rbacMode again.
func TestCreateOrUpdate_DefaultRBACMode(t *testing.T) {
	tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
	require.NoError(t, err)
	helmReleaseKey := client.ObjectKey{Name: HelmReleaseName, Namespace: tenantNamespace}

	tests := []struct {
		name             string
		installedEarlier bool
		requested        []apiv1alpha1.RBACMode
		wantModes        []apiv1alpha1.RBACMode
		wantMarked       bool
	}{
		{
			name:       "new instance defaults to aggregation",
			requested:  []apiv1alpha1.RBACMode{""},
			wantModes:  []apiv1alpha1.RBACMode{apiv1alpha1.RBACModeAggregation},
			wantMarked: true,
		},
		{
			name:       "new instance returns to aggregation when the requested mode is removed",
			requested:  []apiv1alpha1.RBACMode{apiv1alpha1.RBACModeUnrestricted, ""},
			wantModes:  []apiv1alpha1.RBACMode{apiv1alpha1.RBACModeUnrestricted, apiv1alpha1.RBACModeAggregation},
			wantMarked: true,
		},
		{
			name:             "instance installed earlier keeps unrestricted",
			installedEarlier: true,
			requested:        []apiv1alpha1.RBACMode{"", ""},
			wantModes:        []apiv1alpha1.RBACMode{apiv1alpha1.RBACModeUnrestricted, apiv1alpha1.RBACModeUnrestricted},
		},
		{
			name:             "instance installed earlier returns to unrestricted when the requested mode is removed",
			installedEarlier: true,
			requested:        []apiv1alpha1.RBACMode{apiv1alpha1.RBACModeAggregation, ""},
			wantModes:        []apiv1alpha1.RBACMode{apiv1alpha1.RBACModeAggregation, apiv1alpha1.RBACModeUnrestricted},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var objs []client.Object
			if tc.installedEarlier {
				objs = append(objs, &helmv2.HelmRelease{
					ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: tenantNamespace},
					Spec:       helmv2.HelmReleaseSpec{Values: &apiextensionsv1.JSON{Raw: []byte(`{"rbac":{"mode":"unrestricted"}}`)}},
				})
			}
			platformClient := fakePlatformClient(t, objs...)
			r := &KroReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}
			pc := &apiv1alpha1.ProviderConfig{
				Spec: apiv1alpha1.ProviderConfigSpec{
					Versions: []apiv1alpha1.KroVersion{{Version: testKroVersion, ChartVersion: testKroVersion}},
				},
			}

			for i, requested := range tc.requested {
				obj := &apiv1alpha1.Kro{
					ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
					Spec:       apiv1alpha1.KroSpec{Version: testKroVersion, RBACMode: requested},
				}
				_, err := r.CreateOrUpdate(t.Context(), obj, pc, clusteraccess.ClusterContext{})
				require.NoError(t, err)

				helmRel := &helmv2.HelmRelease{}
				require.NoError(t, platformClient.Get(t.Context(), helmReleaseKey, helmRel))
				var values struct {
					RBAC struct {
						Mode apiv1alpha1.RBACMode `json:"mode"`
					} `json:"rbac"`
				}
				require.NotNil(t, helmRel.Spec.Values)
				require.NoError(t, json.Unmarshal(helmRel.Spec.Values.Raw, &values))
				assert.Equal(t, tc.wantModes[i], values.RBAC.Mode, "reconcile %d", i)

				_, marked := helmRel.Annotations[DefaultRBACModeAnnotation]
				assert.Equal(t, tc.wantMarked, marked, "reconcile %d", i)
			}
		})
	}
}

func TestCreateOrUpdate_DefaultRBACModeLookupFails(t *testing.T) {
	platformClient := fake.NewClientBuilder().
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("boom")
			},
		}).
		Build()
	r := &KroReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}
	obj := &apiv1alpha1.Kro{
		ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
		Spec:       apiv1alpha1.KroSpec{Version: testKroVersion},
	}
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.KroVersion{{Version: testKroVersion, ChartVersion: testKroVersion}},
		},
	}

	_, err := r.CreateOrUpdate(t.Context(), obj, pc, clusteraccess.ClusterContext{})
	require.ErrorContains(t, err, "failed to determine default rbac mode")
	require.ErrorContains(t, err, "boom")
}

// TestCreateOrUpdate_DeprecationWarning verifies that the deprecation warning is logged only for an
// instance that runs unrestricted through the default it was installed with. An instance that sets
// unrestricted explicitly, or gets it from the ProviderConfig, is not warned about.
func TestCreateOrUpdate_DeprecationWarning(t *testing.T) {
	tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
	require.NoError(t, err)

	tests := []struct {
		name             string
		installedEarlier bool
		requested        apiv1alpha1.RBACMode
		helmValues       string
		wantWarning      bool
	}{
		{
			name:             "instance installed earlier without a mode",
			installedEarlier: true,
			wantWarning:      true,
		},
		{
			name:             "instance installed earlier requests unrestricted",
			installedEarlier: true,
			requested:        apiv1alpha1.RBACModeUnrestricted,
		},
		{
			name:             "instance installed earlier with unrestricted in the provider config",
			installedEarlier: true,
			helmValues:       `{"rbac":{"mode":"unrestricted"}}`,
		},
		{
			name:      "new instance requests unrestricted",
			requested: apiv1alpha1.RBACModeUnrestricted,
		},
		{
			name: "new instance without a mode",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var objs []client.Object
			if tc.installedEarlier {
				objs = append(objs, &helmv2.HelmRelease{
					ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: tenantNamespace},
				})
			}
			r := &KroReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", fakePlatformClient(t, objs...))}
			version := apiv1alpha1.KroVersion{Version: testKroVersion, ChartVersion: testKroVersion}
			if tc.helmValues != "" {
				version.HelmValues = &apiextensionsv1.JSON{Raw: []byte(tc.helmValues)}
			}
			pc := &apiv1alpha1.ProviderConfig{
				Spec: apiv1alpha1.ProviderConfigSpec{Versions: []apiv1alpha1.KroVersion{version}},
			}
			obj := &apiv1alpha1.Kro{
				ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
				Spec:       apiv1alpha1.KroSpec{Version: testKroVersion, RBACMode: tc.requested},
			}

			var logs bytes.Buffer
			ctx := logf.IntoContext(t.Context(), zap.New(zap.WriteTo(&logs)))
			_, err := r.CreateOrUpdate(ctx, obj, pc, clusteraccess.ClusterContext{})
			require.NoError(t, err)

			// The mode is always logged, which shows that the buffer receives the controller's log.
			require.Contains(t, logs.String(), "resolved rbac mode")
			if tc.wantWarning {
				assert.Contains(t, logs.String(), "DEPRECATION")
			} else {
				assert.NotContains(t, logs.String(), "DEPRECATION")
			}
		})
	}
}

// fakePlatformClient builds a platform cluster client that knows the Flux kinds the controller manages.
func fakePlatformClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sourcev1.AddToScheme(scheme))
	require.NoError(t, helmv2.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func TestDelete_VersionRemovedFromProviderConfig(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sourcev1.AddToScheme(scheme))
	require.NoError(t, helmv2.AddToScheme(scheme))

	tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
	require.NoError(t, err)

	platformClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			&sourcev1.OCIRepository{ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName, Namespace: tenantNamespace}},
			&helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: tenantNamespace}},
		).
		Build()

	obj := &apiv1alpha1.Kro{
		ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
		Spec:       apiv1alpha1.KroSpec{Version: testKroVersion},
	}
	r := &KroReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}
	clusterCtx := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 0, nil)}

	res, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.Nil(t, obj.Status.Resources)

	for _, key := range []client.ObjectKey{
		{Name: OCIRepositoryName, Namespace: tenantNamespace},
		{Name: HelmReleaseName, Namespace: tenantNamespace},
	} {
		err := platformClient.Get(context.Background(), key, &unstructured.Unstructured{})
		assert.Error(t, err, "object %q should be gone", key)
	}
}

func TestDelete_RequeuesWhileObjectsRemain(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sourcev1.AddToScheme(scheme))
	require.NoError(t, helmv2.AddToScheme(scheme))

	platformClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return nil
			},
			// The object accepted the delete but is held by a finalizer, so it is still there.
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return nil
			},
		}).
		Build()

	obj := &apiv1alpha1.Kro{ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace}}
	r := &KroReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}
	clusterCtx := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 0, nil)}

	res, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	assert.NotNil(t, obj.Status.Resources)
}

// fakeMCPCluster builds a cluster whose client answers a ResourceGraphDefinition list
// with the given behaviour: rgdCount items, or listErr if non-nil.
func fakeMCPCluster(t *testing.T, rgdCount int, listErr error) *clusters.Cluster {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				ul, ok := list.(*unstructured.UnstructuredList)
				if !ok {
					return c.List(ctx, list, opts...)
				}
				if listErr != nil {
					return listErr
				}
				for i := 0; i < rgdCount; i++ {
					u := unstructured.Unstructured{}
					u.SetGroupVersionKind(schema.GroupVersionKind{Group: kroAPIGroup, Version: kroAPIVersion, Kind: "ResourceGraphDefinition"})
					u.SetName("rgd-" + string(rune('a'+i)))
					ul.Items = append(ul.Items, u)
				}
				return nil
			},
		}).
		Build()
	return clusters.NewTestClusterFromClient("mcp", fakeClient)
}

func TestCountResourceGraphDefinitions(t *testing.T) {
	tests := []struct {
		name     string
		rgdCount int
		listErr  error
		want     int
		wantErr  bool
	}{
		{name: "none present", rgdCount: 0, want: 0},
		{name: "some present", rgdCount: 3, want: 3},
		{
			name:    "kro CRD not installed -> treated as none",
			listErr: &apimeta.NoKindMatchError{GroupKind: schema.GroupKind{Group: kroAPIGroup, Kind: "ResourceGraphDefinition"}},
			want:    0,
		},
		{
			name:    "unexpected error propagates",
			listErr: errors.New("boom"),
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &KroReconciler{}
			got, err := r.countResourceGraphDefinitions(context.Background(), fakeMCPCluster(t, tc.rgdCount, tc.listErr))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDelete_BlockedByResourceGraphDefinitions(t *testing.T) {
	obj := &apiv1alpha1.Kro{
		ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
	}
	r := &KroReconciler{}
	clusterCtx := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 2, nil)}

	res, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)

	// Deletion is held: we requeue instead of tearing down and dropping the finalizer.
	assert.Equal(t, deletionBlockedRequeue, res.RequeueAfter)
	assert.Equal(t, spruntime.StatusPhaseTerminating, obj.Status.Phase)

	cond := apimeta.FindStatusCondition(obj.Status.Conditions, spruntime.ServiceProviderConditionReady)
	require.NotNil(t, cond)
	assert.Contains(t, cond.Message, "deletion blocked")
	assert.Contains(t, cond.Message, "2 kro ResourceGraphDefinition")
}
