package e2e

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"
	"github.com/openmcp-project/openmcp-testing/pkg/clusterutils"
	"github.com/openmcp-project/openmcp-testing/pkg/conditions"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"

	"github.com/openmcp-project/openmcp-testing/pkg/providers"
	"github.com/openmcp-project/openmcp-testing/pkg/resources"

	apiv1alpha1 "github.com/openmcp-project/service-provider-kro/api/v1alpha1"
)

func TestServiceProvider(t *testing.T) {
	var onboardingList unstructured.UnstructuredList
	mcpName := "test-mcp"
	basicProviderTest := features.New("provider test").
		Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
			if _, err := resources.CreateObjectsFromDir(ctx, c, "platform"); err != nil {
				t.Errorf("failed to create platform cluster objects: %v", err)
			}
			return ctx
		}).
		Setup(providers.CreateMCP(mcpName)).
		Assess("verify service can be successfully consumed",
			func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
				onboardingConfig, err := clusterutils.OnboardingConfig()
				if err != nil {
					t.Error(err)
					return ctx
				}
				objList, err := resources.CreateObjectsFromDir(ctx, onboardingConfig, "onboarding")
				if err != nil {
					t.Errorf("failed to create onboarding cluster objects: %v", err)
					return ctx
				}
				for _, obj := range objList.Items {
					if err := wait.For(conditions.Match(&obj, onboardingConfig, "Ready", corev1.ConditionTrue)); err != nil {
						t.Error(err)
					}
				}
				objList.DeepCopyInto(&onboardingList)
				return ctx
			},
		). // Add Assess to verify that helmRelese and Oci Repo are Ready.
		Assess("verify that helm release and oci repository are ready", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			tenantNamespace, err := libutils.StableMCPNamespace(mcpName, "default")
			if err != nil {
				t.Errorf("failed to get tenant namespace: %v", err)
				return ctx
			}

			helmRelease := &helmv2.HelmRelease{}
			helmRelease.SetName("kro-helm-release")
			helmRelease.SetNamespace(tenantNamespace)

			ociRepo := &sourcev1.OCIRepository{}
			ociRepo.SetName("kro-oci-repository")
			ociRepo.SetNamespace(tenantNamespace)

			if err := wait.For(conditions.Match(helmRelease, config, "Ready", corev1.ConditionTrue), wait.WithTimeout(2*time.Minute)); err != nil {
				t.Errorf("HelmRelease not ready: %v", err)
			}
			if err := wait.For(conditions.Match(ociRepo, config, "Ready", corev1.ConditionTrue), wait.WithTimeout(2*time.Minute)); err != nil {
				t.Errorf("OCIRepository not ready: %v", err)
			}

			return ctx
		}).
		Assess("verify a new instance defaults to the aggregation rbac mode", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			tenantNamespace, err := libutils.StableMCPNamespace(mcpName, "default")
			if err != nil {
				t.Errorf("failed to get tenant namespace: %v", err)
				return ctx
			}

			helmRelease := &helmv2.HelmRelease{}
			if err := config.Client().Resources().Get(ctx, "kro-helm-release", tenantNamespace, helmRelease); err != nil {
				t.Errorf("failed to get HelmRelease: %v", err)
				return ctx
			}
			var values struct {
				RBAC struct {
					Mode string `json:"mode"`
				} `json:"rbac"`
			}
			if helmRelease.Spec.Values == nil {
				t.Errorf("HelmRelease has no values, want rbac.mode %q", apiv1alpha1.RBACModeAggregation)
				return ctx
			}
			if err := json.Unmarshal(helmRelease.Spec.Values.Raw, &values); err != nil {
				t.Errorf("failed to parse HelmRelease values: %v", err)
				return ctx
			}
			if values.RBAC.Mode != string(apiv1alpha1.RBACModeAggregation) {
				t.Errorf("HelmRelease rbac.mode is %q, want %q", values.RBAC.Mode, apiv1alpha1.RBACModeAggregation)
			}

			// The chart only renders this ClusterRole in aggregation mode.
			mcpConfig, err := clusterutils.MCPConfig(ctx, config, mcpName)
			if err != nil {
				t.Errorf("failed to get MCP config: %v", err)
				return ctx
			}
			if err := mcpConfig.Client().Resources().Get(ctx, "kro:controller", "", &rbacv1.ClusterRole{}); err != nil {
				t.Errorf("failed to get aggregation ClusterRole kro:controller from MCP: %v", err)
			}

			return ctx
		}).
		Assess("resources for the kro object contain helm release and oci repository", func(ctx context.Context, t *testing.T, config *envconf.Config) context.Context {
			onboardingConfig, err := clusterutils.OnboardingConfig()
			if err != nil {
				t.Error(err)
				return ctx
			}

			scheme := onboardingConfig.Client().Resources().GetScheme()
			if err := apiv1alpha1.AddToScheme(scheme); err != nil {
				t.Errorf("failed to register kro scheme: %v", err)
				return ctx
			}

			kro := &apiv1alpha1.Kro{}
			if err := onboardingConfig.Client().Resources().Get(ctx, mcpName, corev1.NamespaceDefault, kro); err != nil {
				t.Errorf("failed to get Kro object: %v", err)
				return ctx
			}

			var hasOCI, hasHelm bool
			for _, r := range kro.Status.Resources {
				switch r.Kind {
				case "OCIRepository":
					hasOCI = true
					if r.Phase != apiv1alpha1.Ready {
						t.Errorf("OCIRepository phase is %q, want %q", r.Phase, apiv1alpha1.Ready)
					}
				case "HelmRelease":
					hasHelm = true
					if r.Phase != apiv1alpha1.Ready {
						t.Errorf("HelmRelease phase is %q, want %q", r.Phase, apiv1alpha1.Ready)
					}
				}
			}
			if !hasOCI {
				t.Errorf("Kro status resources do not contain OCIRepository, got: %v", kro.Status.Resources)
			}
			if !hasHelm {
				t.Errorf("Kro status resources do not contain HelmRelease, got: %v", kro.Status.Resources)
			}

			return ctx
		}).
		Assess("verify domain objects can be created", providers.ImportDomainAPIs(mcpName, "mcp")).
		Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
			// Remove things first because of the finalizer.
			mcpConfig, err := clusterutils.MCPConfig(ctx, c, mcpName)
			if err != nil {
				t.Errorf("failed to get MCP config: %v", err)
			}

			rgd := &unstructured.Unstructured{}
			rgd.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   "kro.run",
				Version: "v1alpha1",
				Kind:    "ResourceGraphDefinition",
			})
			rgd.SetName("noop") // cluster-scoped, no namespace
			if err := resources.DeleteObject(ctx, mcpConfig, rgd, wait.WithTimeout(time.Minute)); err != nil {
				t.Errorf("failed to delete ResourceGraphDefinition from MCP: %v", err)
			}

			onboardingConfig, err := clusterutils.OnboardingConfig()
			if err != nil {
				t.Error(err)
				return ctx
			}
			for _, obj := range onboardingList.Items {
				if err := resources.DeleteObject(ctx, onboardingConfig, &obj, wait.WithTimeout(time.Minute)); err != nil {
					t.Errorf("failed to delete onboarding object: %v", err)
				}
			}
			return ctx
		}).
		Teardown(providers.DeleteMCP("test-mcp", wait.WithTimeout(5*time.Minute)))
	testenv.Test(t, basicProviderTest.Feature())
}
