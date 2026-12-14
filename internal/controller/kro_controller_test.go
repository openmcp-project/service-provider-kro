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
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

	spruntime "github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/remoteplacement"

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
				HelmValues:   &apiextensionsv1.JSON{Raw: []byte(`{"rbac":{"mode":"aggregation"}}`)},
				LockRBACMode: true,
			}},
		},
	}
	r := &KroReconciler{}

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

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sourcev1.AddToScheme(scheme))
	require.NoError(t, helmv2.AddToScheme(scheme))
	return scheme
}

func TestCreateOrUpdate_MCPPlacement(t *testing.T) {
	scheme := newTestScheme(t)
	tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
	require.NoError(t, err)

	platformClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "chart-pull", Namespace: "provider-ns"},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "img-pull", Namespace: "provider-ns"},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"img":{}}}`)},
			},
		).
		Build()
	mcpClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	obj := &apiv1alpha1.Kro{
		ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
		Spec:       apiv1alpha1.KroSpec{Version: testKroVersion, RBACMode: apiv1alpha1.RBACModeUnrestricted},
	}
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.KroVersion{{
				Version:         testKroVersion,
				ChartVersion:    "0.9.3",
				ChartPullSecret: "chart-pull",
				HelmValues:      &apiextensionsv1.JSON{Raw: []byte(`{"imagePullSecrets":[{"name":"img-pull"}],"config":{"logLevel":"info"}}`)},
			}},
		},
	}
	r := &KroReconciler{
		PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
		PodNamespace:    "provider-ns",
		Placement:       remoteplacement.PlacementMCP,
	}
	clusterCtx := clusteraccess.ClusterContext{
		MCPCluster:         clusters.NewTestClusterFromClient("mcp", mcpClient),
		MCPAccessSecretKey: client.ObjectKey{Namespace: tenantNamespace, Name: "mcp-access"},
	}

	_, err = r.CreateOrUpdate(context.Background(), obj, pc, clusterCtx)
	require.NoError(t, err)

	hr := &helmv2.HelmRelease{}
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: HelmReleaseName}, hr))
	assert.Equal(t, apiv1alpha1.DefaultReleaseName, hr.Spec.ReleaseName)
	assert.Equal(t, KroSystemNamespace, hr.Spec.TargetNamespace)
	assert.Equal(t, KroSystemNamespace, hr.Spec.StorageNamespace)
	assert.Equal(t, helmv2.Create, hr.Spec.Install.CRDs)
	assert.True(t, hr.Spec.Install.CreateNamespace)
	assert.Equal(t, helmv2.CreateReplace, hr.Spec.Upgrade.CRDs)
	assert.Empty(t, hr.Spec.PostRenderers)
	require.NotNil(t, hr.Spec.KubeConfig)
	require.NotNil(t, hr.Spec.KubeConfig.SecretRef)
	assert.Equal(t, "mcp-access", hr.Spec.KubeConfig.SecretRef.Name)
	assert.Equal(t, "kubeconfig", hr.Spec.KubeConfig.SecretRef.Key)

	// Image pull secret replicated to kro-system on MCP, NOT to tenantNamespace on platform.
	mcpImgSecret := &corev1.Secret{}
	require.NoError(t, mcpClient.Get(context.Background(), client.ObjectKey{Namespace: KroSystemNamespace, Name: "img-pull"}, mcpImgSecret))
	assert.Equal(t, []byte(`{"auths":{"img":{}}}`), mcpImgSecret.Data[corev1.DockerConfigJsonKey])
	err = platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: "img-pull"}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err))

	// Remote credential copy must NOT be created in mcp placement.
	err = platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: RemoteCredentialName}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestCreateOrUpdate_PlatformPlacement(t *testing.T) {
	scheme := newTestScheme(t)
	tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
	require.NoError(t, err)

	kubeconfigV1 := []byte("apiVersion: v1\nkind: Config\ncurrent-context: ctx-1\n")
	hashV1 := fmt.Sprintf("%x", sha256.Sum256(kubeconfigV1))

	platformClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "mcp-access", Namespace: tenantNamespace},
				Type:       corev1.SecretTypeOpaque,
				Data:       map[string][]byte{"kubeconfig": kubeconfigV1},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "chart-pull", Namespace: "provider-ns"},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "img-pull", Namespace: "provider-ns"},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"img":{}}}`)},
			},
		).
		Build()
	mcpClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	obj := &apiv1alpha1.Kro{
		ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
		Spec:       apiv1alpha1.KroSpec{Version: testKroVersion, RBACMode: apiv1alpha1.RBACModeUnrestricted},
	}
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.KroVersion{{
				Version:         testKroVersion,
				ChartVersion:    "0.10.0",
				ChartPullSecret: "chart-pull",
				HelmValues:      &apiextensionsv1.JSON{Raw: []byte(`{"imagePullSecrets":[{"name":"img-pull"}],"config":{"logLevel":"debug"}}`)},
			}},
		},
	}
	r := &KroReconciler{
		PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
		PodNamespace:    "provider-ns",
		Placement:       remoteplacement.PlacementPlatform,
	}
	clusterCtx := clusteraccess.ClusterContext{
		MCPCluster:         clusters.NewTestClusterFromClient("mcp", mcpClient),
		MCPAccessSecretKey: client.ObjectKey{Namespace: tenantNamespace, Name: "mcp-access"},
	}

	_, err = r.CreateOrUpdate(context.Background(), obj, pc, clusterCtx)
	require.NoError(t, err)

	// tenantNamespace ensured on platform cluster.
	ns := &corev1.Namespace{}
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Name: tenantNamespace}, ns))

	// MCP credential copied to sp-kro-mcp-access in tenantNamespace.
	credCopy := &corev1.Secret{}
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: RemoteCredentialName}, credCopy))
	assert.Equal(t, corev1.SecretTypeOpaque, credCopy.Type)
	assert.Equal(t, kubeconfigV1, credCopy.Data["kubeconfig"])

	// Image pull secret replicated to tenantNamespace on platform cluster, NOT kro-system on MCP.
	platImgSecret := &corev1.Secret{}
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: "img-pull"}, platImgSecret))
	assert.Equal(t, []byte(`{"auths":{"img":{}}}`), platImgSecret.Data[corev1.DockerConfigJsonKey])
	err = mcpClient.Get(context.Background(), client.ObjectKey{Namespace: KroSystemNamespace, Name: "img-pull"}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err))

	// HelmRelease targets tenantNamespace locally on platform cluster without spec.kubeConfig.
	hr := &helmv2.HelmRelease{}
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: HelmReleaseName}, hr))
	assert.Nil(t, hr.Spec.KubeConfig)
	assert.Equal(t, fmt.Sprintf("%s-kro", tenantNamespace), hr.Spec.ReleaseName)
	assert.Equal(t, tenantNamespace, hr.Spec.TargetNamespace)
	assert.Equal(t, tenantNamespace, hr.Spec.StorageNamespace)
	assert.Equal(t, helmv2.Skip, hr.Spec.Install.CRDs)
	assert.False(t, hr.Spec.Install.CreateNamespace)
	assert.Equal(t, helmv2.Skip, hr.Spec.Upgrade.CRDs)
	require.Len(t, hr.Spec.PostRenderers, 1)
	require.Len(t, hr.Spec.PostRenderers[0].Kustomize.Patches, 6)
	assert.Equal(t, "CustomResourceDefinition", hr.Spec.PostRenderers[0].Kustomize.Patches[0].Target.Kind)
	assert.Contains(t, hr.Spec.PostRenderers[0].Kustomize.Patches[0].Patch, "$patch: delete")
	assert.Equal(t, remoteDeploymentLabelSelector, hr.Spec.PostRenderers[0].Kustomize.Patches[5].Target.LabelSelector)
	assert.Contains(t, hr.Spec.PostRenderers[0].Kustomize.Patches[5].Patch, hashV1)
	assert.Contains(t, hr.Spec.PostRenderers[0].Kustomize.Patches[5].Patch, `"name":"kro"`)
	assert.Contains(t, hr.Spec.PostRenderers[0].Kustomize.Patches[5].Patch, RemoteCredentialName)

	var vals struct {
		RBAC struct {
			Mode string `json:"mode"`
		} `json:"rbac"`
		Config struct {
			LogLevel string `json:"logLevel"`
		} `json:"config"`
	}
	require.NotNil(t, hr.Spec.Values)
	require.NoError(t, json.Unmarshal(hr.Spec.Values.Raw, &vals))
	assert.Equal(t, "unrestricted", vals.RBAC.Mode)
	assert.Equal(t, "debug", vals.Config.LogLevel)

	// Rotate the MCP kubeconfig and verify both sp-kro-mcp-access and the postRenderer hash annotation update.
	kubeconfigV2 := []byte("apiVersion: v1\nkind: Config\ncurrent-context: ctx-2\n")
	hashV2 := fmt.Sprintf("%x", sha256.Sum256(kubeconfigV2))
	src := &corev1.Secret{}
	require.NoError(t, platformClient.Get(context.Background(), clusterCtx.MCPAccessSecretKey, src))
	src.Data["kubeconfig"] = kubeconfigV2
	require.NoError(t, platformClient.Update(context.Background(), src))

	_, err = r.CreateOrUpdate(context.Background(), obj, pc, clusterCtx)
	require.NoError(t, err)

	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: RemoteCredentialName}, credCopy))
	assert.Equal(t, kubeconfigV2, credCopy.Data["kubeconfig"])
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: HelmReleaseName}, hr))
	assert.Contains(t, hr.Spec.PostRenderers[0].Kustomize.Patches[5].Patch, hashV2)
}

func TestCreateOrUpdate_PlatformPlacement_RejectsAggregationRBAC(t *testing.T) {
	scheme := newTestScheme(t)
	tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
	require.NoError(t, err)

	platformClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	obj := &apiv1alpha1.Kro{
		ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
		Spec:       apiv1alpha1.KroSpec{Version: testKroVersion, RBACMode: apiv1alpha1.RBACModeAggregation},
	}
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.KroVersion{{Version: testKroVersion, ChartVersion: "0.10.0"}},
		},
	}
	r := &KroReconciler{
		PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
		PodNamespace:    "provider-ns",
		Placement:       remoteplacement.PlacementPlatform,
	}

	_, err = r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{})
	// IgnoreInvalidUserInput suppresses requeue while marking status Progressing with ReconcileError.
	require.NoError(t, err)
	assert.Equal(t, spruntime.StatusPhaseProgressing, obj.Status.Phase)
	cond := apimeta.FindStatusCondition(obj.Status.Conditions, spruntime.ServiceProviderConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, conditionReasonError, cond.Reason)
	assert.Contains(t, cond.Message, "does not support rbacMode")
	assert.True(t, apierrors.IsNotFound(platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: HelmReleaseName}, &helmv2.HelmRelease{})))
}

func TestCreateOrUpdate_PlatformPlacement_MissingCredential(t *testing.T) {
	scheme := newTestScheme(t)
	tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		objects []client.Object
	}{
		{
			name:    "secret not found",
			objects: nil,
		},
		{
			name: "secret missing kubeconfig key",
			objects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "mcp-access", Namespace: tenantNamespace},
					Data:       map[string][]byte{"other": []byte("value")},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platformClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.objects...).Build()
			obj := &apiv1alpha1.Kro{
				ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
				Spec:       apiv1alpha1.KroSpec{Version: testKroVersion},
			}
			pc := &apiv1alpha1.ProviderConfig{
				Spec: apiv1alpha1.ProviderConfigSpec{
					Versions: []apiv1alpha1.KroVersion{{Version: testKroVersion, ChartVersion: "0.10.0"}},
				},
			}
			r := &KroReconciler{
				PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
				PodNamespace:    "provider-ns",
				Placement:       remoteplacement.PlacementPlatform,
			}
			_, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{
				MCPAccessSecretKey: client.ObjectKey{Namespace: tenantNamespace, Name: "mcp-access"},
			})
			require.Error(t, err)
			assert.Equal(t, spruntime.StatusPhaseProgressing, obj.Status.Phase)
		})
	}
}

func TestDelete_PlatformPlacement_CredentialRetention(t *testing.T) {
	scheme := newTestScheme(t)
	tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
	require.NoError(t, err)

	// Step 1: HelmRelease has a finalizer so it stays present after Delete is requested.
	// sp-kro-mcp-access MUST be retained while HelmRelease (or OCIRepository) still exists.
	platformClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			&helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:       HelmReleaseName,
					Namespace:  tenantNamespace,
					Finalizers: []string{"finalizers.fluxcd.io"},
				},
			},
			&sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName, Namespace: tenantNamespace},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: RemoteCredentialName, Namespace: tenantNamespace},
				Data:       map[string][]byte{"kubeconfig": []byte("kubeconfig-bytes")},
			},
		).
		Build()

	obj := &apiv1alpha1.Kro{ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace}}
	r := &KroReconciler{
		PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
		Placement:       remoteplacement.PlacementPlatform,
	}
	clusterCtx := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 0, nil)}

	res, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	// Credential MUST still exist while HelmRelease is terminating.
	cred := &corev1.Secret{}
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: RemoteCredentialName}, cred))
	assert.True(t, cred.DeletionTimestamp.IsZero())

	// Step 2: Remove finalizer from HelmRelease so it actually disappears.
	hr := &helmv2.HelmRelease{}
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: HelmReleaseName}, hr))
	hr.Finalizers = nil
	require.NoError(t, platformClient.Update(context.Background(), hr))

	// Now both HelmRelease and OCIRepository are gone, so sp-kro-mcp-access MUST be deleted.
	res, err = r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.Nil(t, obj.Status.Resources)

	err = platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: RemoteCredentialName}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestDelete_PlatformPlacement_BlockedByResourceGraphDefinitions(t *testing.T) {
	scheme := newTestScheme(t)
	tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
	require.NoError(t, err)

	platformClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			&helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: tenantNamespace}},
			&sourcev1.OCIRepository{ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName, Namespace: tenantNamespace}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: RemoteCredentialName, Namespace: tenantNamespace}},
		).
		Build()

	obj := &apiv1alpha1.Kro{ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace}}
	r := &KroReconciler{
		PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
		Placement:       remoteplacement.PlacementPlatform,
	}
	clusterCtx := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 1, nil)}

	res, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)
	assert.Equal(t, deletionBlockedRequeue, res.RequeueAfter)

	// Everything remains intact while blocked by RGDs.
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: HelmReleaseName}, &helmv2.HelmRelease{}))
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: OCIRepositoryName}, &sourcev1.OCIRepository{}))
	require.NoError(t, platformClient.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: RemoteCredentialName}, &corev1.Secret{}))
}

func TestDelete_PlatformPlacement_CredentialAlreadyGone(t *testing.T) {
	scheme := newTestScheme(t)
	platformClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	obj := &apiv1alpha1.Kro{ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace}}
	r := &KroReconciler{
		PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
		Placement:       remoteplacement.PlacementPlatform,
	}
	clusterCtx := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 0, nil)}

	res, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.Nil(t, obj.Status.Resources)
}
