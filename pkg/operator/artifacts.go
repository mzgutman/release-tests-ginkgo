package operator

import (
	"context"
	"fmt"
	"log"
	"time"

	. "github.com/onsi/gomega" //nolint:revive,staticcheck // dot import is idiomatic for Gomega

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"

	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/clients"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/config"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/store"
)

const (
	// FeatureFlagsConfigMap is the Tekton Pipelines feature-flags ConfigMap in
	// the target namespace. It is created and owned by the Tekton Operator.
	FeatureFlagsConfigMap = "feature-flags"

	// EnableArtifactsKey is the feature-flags key that gates the artifacts
	// API (TEP-0192/0193). It is propagated from
	// spec.pipeline.enable-artifacts on the TektonConfig CR.
	EnableArtifactsKey = "enable-artifacts"
)

// GetEnableArtifacts reads spec.pipeline.enable-artifacts from the TektonConfig
// CR. Returns "true" or "false" when set, and "" when the field is unset
// (which the operator treats as false).
func GetEnableArtifacts() string {
	return GetTektonConfigField("{.spec.pipeline.enable-artifacts}")
}

// SetEnableArtifacts patches spec.pipeline.enable-artifacts on the TektonConfig
// CR and waits for the operator to finish reconciling. The feature-flags
// ConfigMap is updated as part of that reconcile; use AssertFeatureFlagsValue
// to observe it.
//
// Requires an operator that supports the field (tektoncd/operator#4569);
// against an older operator the patch is rejected by CRD validation.
func SetEnableArtifacts(cs *clients.Clients, enabled bool) {
	patch := fmt.Sprintf(`{"spec":{"pipeline":{"%s":%t}}}`, EnableArtifactsKey, enabled)
	patchTektonConfig(cs, patch)
	EnsureTektonConfigStatusInstalled(cs.TektonConfig(), store.GetCRNames())
}

// ResetEnableArtifacts removes spec.pipeline.enable-artifacts from the
// TektonConfig CR (JSON merge patch with null), returning the CR to its
// default state, and waits for the operator to finish reconciling.
func ResetEnableArtifacts(cs *clients.Clients) {
	patch := fmt.Sprintf(`{"spec":{"pipeline":{"%s":null}}}`, EnableArtifactsKey)
	patchTektonConfig(cs, patch)
	EnsureTektonConfigStatusInstalled(cs.TektonConfig(), store.GetCRNames())
}

// patchTektonConfig applies a JSON merge patch to the TektonConfig CR.
func patchTektonConfig(cs *clients.Clients, patch string) {
	log.Printf("Patching TektonConfig: %s", patch)
	_, err := cs.TektonConfig().Patch(
		context.TODO(), store.GetCRNames().TektonConfig,
		types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to patch TektonConfig with %s", patch)
}

// AssertFeatureFlagsValue polls the feature-flags ConfigMap in ns until
// Data[key] == want, or the timeout is reached. This is the primary
// assertion for config the operator propagates to Pipelines.
func AssertFeatureFlagsValue(cs *clients.Clients, ns, key, want string, timeout time.Duration) {
	err := wait.PollUntilContextTimeout(cs.Ctx, config.APIRetry, timeout, true,
		func(context.Context) (bool, error) {
			cm, err := cs.KubeClient.Kube.CoreV1().ConfigMaps(ns).Get(
				context.TODO(), FeatureFlagsConfigMap, metav1.GetOptions{})
			if err != nil {
				log.Printf("Waiting for ConfigMap %s/%s: %v", ns, FeatureFlagsConfigMap, err)
				return false, nil
			}
			if v, ok := cm.Data[key]; ok && v == want {
				log.Printf("ConfigMap %s/%s: confirmed %s=%q", ns, FeatureFlagsConfigMap, key, want)
				return true, nil
			}
			log.Printf("ConfigMap %s/%s: waiting for %s=%q (got %q)", ns, FeatureFlagsConfigMap, key, want, cm.Data[key])
			return false, nil
		})
	Expect(err).NotTo(HaveOccurred(),
		"feature-flags ConfigMap %s/%s does not have %s=%q after waiting",
		ns, FeatureFlagsConfigMap, key, want)
}

// SetFeatureFlagsValueDirectly writes key=value into the feature-flags
// ConfigMap by hand, bypassing the TektonConfig CR. Drift tests use this to
// prove the operator reverts manual changes to a ConfigMap it owns.
func SetFeatureFlagsValueDirectly(cs *clients.Clients, ns, key, value string) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := cs.KubeClient.Kube.CoreV1().ConfigMaps(ns).Get(
			context.TODO(), FeatureFlagsConfigMap, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[key] = value
		_, err = cs.KubeClient.Kube.CoreV1().ConfigMaps(ns).Update(
			context.TODO(), cm, metav1.UpdateOptions{})
		return err
	})
	Expect(err).NotTo(HaveOccurred(),
		"failed to set %s=%q directly on ConfigMap %s/%s", key, value, ns, FeatureFlagsConfigMap)
	log.Printf("Hand-edited ConfigMap %s/%s: %s=%q (bypassing TektonConfig)", ns, FeatureFlagsConfigMap, key, value)
}
