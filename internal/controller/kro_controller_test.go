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
	"errors"
	"testing"
	"time"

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
		name        string
		generation  int64
		conditions  []metav1.Condition
		wantPhase   apiv1alpha1.InstancePhase
		wantMsg     string
		wantWorking bool
	}{
		{
			name:        "no conditions",
			conditions:  nil,
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "",
			wantWorking: true,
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
			// helm-controller's end state after a prerequisite failure: it marks Reconciling at the start of
			// the reconcile and doesn't remove it when it fails.
			name: "helm-controller failure keeps reconciling but is not working",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionFalse,
					Reason:  "ValuesError",
					Message: "could not resolve values",
				},
				{
					Type:    meta.ReconcilingCondition,
					Status:  metav1.ConditionTrue,
					Reason:  meta.ProgressingReason,
					Message: "Fulfilling prerequisites",
				},
			},
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "could not resolve values",
			wantWorking: false,
		},
		{
			// source-controller's end state after a failed fetch: Reconciling stays, reason ProgressingWithRetry.
			name: "source-controller fetch failure keeps reconciling but is not working",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionFalse,
					Reason:  sourcev1.ReadOperationFailedReason,
					Message: "tag not found",
				},
				{
					Type:   sourcev1.FetchFailedCondition,
					Status: metav1.ConditionTrue,
					Reason: sourcev1.ReadOperationFailedReason,
				},
				{
					Type:   meta.ReconcilingCondition,
					Status: metav1.ConditionTrue,
					Reason: meta.ProgressingWithRetryReason,
				},
			},
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "tag not found",
			wantWorking: false,
		},
		{
			name: "ready unknown while an action runs is working",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionUnknown,
					Reason:  meta.ProgressingReason,
					Message: "Running 'upgrade' action",
				},
				{
					Type:   meta.ReconcilingCondition,
					Status: metav1.ConditionTrue,
					Reason: meta.ProgressingReason,
				},
			},
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "Running 'upgrade' action",
			wantWorking: true,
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
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "reconciliation in progress",
			wantWorking: true,
		},
		{
			name: "ready missing among other conditions",
			conditions: []metav1.Condition{
				{
					Type:   meta.StalledCondition,
					Status: metav1.ConditionFalse,
				},
			},
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "",
			wantWorking: true,
		},
		{
			name: "stalled carries stalled message",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionFalse,
					Message: "install failed",
				},
				{
					Type:    meta.StalledCondition,
					Status:  metav1.ConditionTrue,
					Message: "install retries exhausted",
				},
			},
			wantPhase: apiv1alpha1.Failed,
			wantMsg:   "install retries exhausted",
		},
		{
			name:       "ready of an older generation",
			generation: 2,
			conditions: []metav1.Condition{
				{
					Type:               meta.ReadyCondition,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: 1,
				},
			},
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "Waiting for Flux to reconcile the latest changes",
			wantWorking: true,
		},
		{
			name:       "stalled of an older generation",
			generation: 2,
			conditions: []metav1.Condition{
				{
					Type:               meta.ReadyCondition,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: 1,
				},
				{
					Type:               meta.StalledCondition,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: 1,
				},
			},
			wantPhase:   apiv1alpha1.Progressing,
			wantMsg:     "Waiting for Flux to reconcile the latest changes",
			wantWorking: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			phase, msg, working := resourceStatus(tc.generation, tc.conditions)
			if phase != tc.wantPhase {
				t.Errorf("phase: got %q, want %q", phase, tc.wantPhase)
			}
			if msg != tc.wantMsg {
				t.Errorf("message: got %q, want %q", msg, tc.wantMsg)
			}
			if working != tc.wantWorking {
				t.Errorf("working: got %v, want %v", working, tc.wantWorking)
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

func TestCreateOrUpdate_RequeuesWhileProgressing(t *testing.T) {
	const (
		currentRevision  = testKroVersion + "@sha256:current"
		currentDigest    = "sha256:current"
		previousRevision = "0.9.2@sha256:previous"
		previousDigest   = "sha256:previous"
		// A non-semver tag: helm-controller records the whole revision, not just its digest.
		latestCurrentRevision  = "latest@sha256:current"
		latestPreviousRevision = "latest@sha256:previous"
	)
	readyConditions := []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "Succeeded"}}
	stalledConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed"},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue, Reason: "RetriesExceeded"},
	}
	failedConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "boom"},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue, Reason: "RetriesExceeded"},
	}
	// The condition sets below are what Flux leaves on the objects. A failure without stalling keeps
	// Reconciling=True; only Ready tells busy (Unknown) from failed (False).
	// helm-controller after an install failure with retries left.
	hrFailedConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "boom"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
	}
	// helm-controller while it runs an upgrade.
	hrBusyConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: meta.ProgressingReason, Message: "Running 'upgrade' action"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason},
	}
	// source-controller after a failed fetch of a missing tag, and helm-controller waiting for that source.
	ociFetchFailedConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: sourcev1.ReadOperationFailedReason, Message: "tag not found"},
		{Type: sourcev1.FetchFailedCondition, Status: metav1.ConditionTrue, Reason: sourcev1.ReadOperationFailedReason},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
	}
	hrSourceNotReadyConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "SourceNotReady", Message: "source not ready"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason, Message: "Fulfilling prerequisites"},
	}
	tests := []struct {
		name             string
		ociConditions    []metav1.Condition
		ociRevision      string
		hrConditions     []metav1.Condition
		hrGeneration     int64
		hrDigest         string
		wantRequeueAfter time.Duration
		wantPhase        string
		wantHRMsg        string
	}{
		{
			name:             "not ready requeues",
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "only OCIRepository ready requeues",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "only HelmRelease ready requeues",
			hrConditions:     readyConditions,
			hrDigest:         currentDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease ready for an older generation requeues",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     readyConditions,
			hrGeneration:     1,
			hrDigest:         currentDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease ready for the previous chart requeues",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     readyConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:          "stalled HelmRelease doesn't requeue",
			ociConditions: readyConditions,
			ociRevision:   currentRevision,
			hrConditions:  stalledConditions,
			hrDigest:      currentDigest,
			wantPhase:     spruntime.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease stalled on the previous chart requeues",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     stalledConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			// helm-controller can stall before recording any attempt (e.g. an invalid CEL expression).
			name:          "HelmRelease stalled before any attempt doesn't requeue",
			ociConditions: readyConditions,
			ociRevision:   currentRevision,
			hrConditions:  failedConditions,
			wantPhase:     spruntime.StatusPhaseProgressing,
		},
		{
			name:             "stalled HelmRelease while the OCIRepository is progressing requeues",
			ociRevision:      previousRevision,
			hrConditions:     stalledConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			// Mirror of the case above: a stalled source can't be cleared by a progressing HelmRelease
			// waiting on it, so polling is futile. Surface the stall and stop requeuing.
			name:          "stalled OCIRepository while the HelmRelease is progressing doesn't requeue",
			ociConditions: stalledConditions,
			wantPhase:     spruntime.StatusPhaseProgressing,
		},
		{
			// Flux's own failure message must survive while the verdict is discarded as the previous chart's.
			name:             "HelmRelease failed on the previous chart keeps Flux's message",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     failedConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
			wantHRMsg:        "boom",
		},
		{
			// helm-controller deletes Stalled when it reconciles the new artifact, so a values error on the
			// new chart, raised before the digest is recorded, is a failure and backs off.
			name:          "HelmRelease values error before recording the current chart backs off",
			ociConditions: readyConditions,
			ociRevision:   currentRevision,
			hrConditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "ValuesError", Message: "could not resolve values"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason, Message: "Fulfilling prerequisites"},
			},
			hrDigest:         previousDigest,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
			wantHRMsg:        "could not resolve values",
		},
		{
			// Flux failed the current chart without stalling; polling every 10s won't fix it, so back off.
			name:             "HelmRelease failed on the current chart without stalling backs off",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     hrFailedConditions,
			hrDigest:         currentDigest,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
			wantHRMsg:        "boom",
		},
		{
			name:             "HelmRelease upgrading the current chart requeues fast",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     hrBusyConditions,
			hrDigest:         currentDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			// A typo'd chart version: the OCIRepository can't fetch the tag and the HelmRelease waits for it.
			name:             "missing chart tag backs off",
			ociConditions:    ociFetchFailedConditions,
			hrConditions:     hrSourceNotReadyConditions,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:          "ready doesn't requeue",
			ociConditions: readyConditions,
			ociRevision:   currentRevision,
			hrConditions:  readyConditions,
			hrDigest:      currentDigest,
			wantPhase:     spruntime.StatusPhaseReady,
		},
		{
			name:          "ready on the current non-semver tag doesn't requeue",
			ociConditions: readyConditions,
			ociRevision:   latestCurrentRevision,
			hrConditions:  readyConditions,
			hrDigest:      latestCurrentRevision,
			wantPhase:     spruntime.StatusPhaseReady,
		},
		{
			name:             "HelmRelease ready for the previous non-semver tag requeues",
			ociConditions:    readyConditions,
			ociRevision:      latestCurrentRevision,
			hrConditions:     readyConditions,
			hrDigest:         latestPreviousRevision,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, sourcev1.AddToScheme(scheme))
			require.NoError(t, helmv2.AddToScheme(scheme))

			tenantNamespace, err := libutils.StableMCPNamespace(testKroName, testKroNamespace)
			require.NoError(t, err)
			ociRepo := &sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName, Namespace: tenantNamespace},
				Status:     sourcev1.OCIRepositoryStatus{Conditions: tc.ociConditions},
			}
			if tc.ociRevision != "" {
				ociRepo.Status.Artifact = &meta.Artifact{Revision: tc.ociRevision}
			}
			platformClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(
					ociRepo,
					&helmv2.HelmRelease{
						ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: tenantNamespace, Generation: tc.hrGeneration},
						Status:     helmv2.HelmReleaseStatus{Conditions: tc.hrConditions, LastAttemptedRevisionDigest: tc.hrDigest},
					},
				).
				Build()

			obj := &apiv1alpha1.Kro{
				ObjectMeta: metav1.ObjectMeta{Name: testKroName, Namespace: testKroNamespace},
				Spec:       apiv1alpha1.KroSpec{Version: testKroVersion},
			}
			pc := &apiv1alpha1.ProviderConfig{
				Spec: apiv1alpha1.ProviderConfigSpec{
					Versions: []apiv1alpha1.KroVersion{{Version: testKroVersion, ChartVersion: testKroVersion}},
				},
			}
			r := &KroReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}

			res, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 0, nil)})
			require.NoError(t, err)
			assert.Equal(t, tc.wantRequeueAfter, res.RequeueAfter)
			assert.Equal(t, tc.wantPhase, obj.Status.Phase)
			if tc.wantHRMsg != "" {
				require.Len(t, obj.Status.Resources, 2)
				assert.Equal(t, "HelmRelease", obj.Status.Resources[1].Kind)
				assert.Contains(t, obj.Status.Resources[1].Message, tc.wantHRMsg)
			}
		})
	}
}

func TestArtifactDigest(t *testing.T) {
	assert.Equal(t, "sha256:abc", artifactDigest("0.1.0@sha256:abc"))
	assert.Equal(t, "sha256:abc", artifactDigest("sha256:abc"))
}

func TestAttemptedArtifact(t *testing.T) {
	tests := []struct {
		lastAttempted string
		revision      string
		want          bool
	}{
		{lastAttempted: "sha256:a", revision: "3.0.0@sha256:a", want: true},
		{lastAttempted: "latest@sha256:a", revision: "latest@sha256:a", want: true},
		{lastAttempted: "sha256:a", revision: "sha256:a", want: true},
		{lastAttempted: "sha256:b", revision: "latest@sha256:a", want: false},
		{lastAttempted: "sha256:b", revision: "3.0.0@sha256:a", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.revision+" vs "+tc.lastAttempted, func(t *testing.T) {
			assert.Equal(t, tc.want, attemptedArtifact(tc.lastAttempted, tc.revision))
		})
	}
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
