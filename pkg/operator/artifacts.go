package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	. "github.com/onsi/gomega" //nolint:revive,staticcheck // dot import is idiomatic for Gomega

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"

	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/clients"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/cmd"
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

	// ArtifactStorageConfigMap is the Tekton Pipelines artifact storage
	// ConfigMap in the target namespace. When managed through
	// spec.pipeline.options.configMaps on the TektonConfig CR it is created
	// and owned by the Tekton Operator, even though it is not part of the
	// operator's base manifest (the options transformer creates missing
	// ConfigMaps).
	ArtifactStorageConfigMap = "config-artifact-storage"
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

// SetEnableArtifactsReliably enables/disables the artifacts gate and verifies
// the feature-flags ConfigMap actually reached the wanted value, healing any
// drift left on the cluster: the operator only rewrites the feature-flags
// ConfigMap on a real spec.pipeline.enable-artifacts transition, so patching
// the already-set value is a no-op that leaves a manually drifted ConfigMap
// untouched. Forcing a transition through the opposite value guarantees a
// reconcile.
func SetEnableArtifactsReliably(cs *clients.Clients, enabled bool) {
	SetEnableArtifacts(cs, !enabled)
	AssertFeatureFlagsValue(cs, config.TargetNamespace, EnableArtifactsKey,
		fmt.Sprintf("%t", !enabled), config.APITimeout)
	SetEnableArtifacts(cs, enabled)
	AssertFeatureFlagsValue(cs, config.TargetNamespace, EnableArtifactsKey,
		fmt.Sprintf("%t", enabled), config.APITimeout)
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
	assertConfigMapValue(cs, ns, FeatureFlagsConfigMap, key, want, timeout)
}

// AssertArtifactStorageValue polls the config-artifact-storage ConfigMap in
// the target namespace until Data[key] == want, or the timeout is reached.
func AssertArtifactStorageValue(cs *clients.Clients, key, want string) {
	assertConfigMapValue(cs, config.TargetNamespace, ArtifactStorageConfigMap, key, want, config.APITimeout)
}

// assertConfigMapValue polls the named ConfigMap until Data[key] == want.
func assertConfigMapValue(cs *clients.Clients, ns, name, key, want string, timeout time.Duration) {
	err := wait.PollUntilContextTimeout(cs.Ctx, config.APIRetry, timeout, true,
		func(context.Context) (bool, error) {
			cm, err := cs.KubeClient.Kube.CoreV1().ConfigMaps(ns).Get(
				context.TODO(), name, metav1.GetOptions{})
			if err != nil {
				log.Printf("Waiting for ConfigMap %s/%s: %v", ns, name, err)
				return false, nil
			}
			if v, ok := cm.Data[key]; ok && v == want {
				log.Printf("ConfigMap %s/%s: confirmed %s=%q", ns, name, key, want)
				return true, nil
			}
			log.Printf("ConfigMap %s/%s: waiting for %s=%q (got %q)", ns, name, key, want, cm.Data[key])
			return false, nil
		})
	Expect(err).NotTo(HaveOccurred(),
		"ConfigMap %s/%s does not have %s=%q after waiting", ns, name, key, want)
}

// SetFeatureFlagsValueDirectly writes key=value into the feature-flags
// ConfigMap by hand, bypassing the TektonConfig CR. Drift tests use this to
// prove the operator reverts manual changes to a ConfigMap it owns.
func SetFeatureFlagsValueDirectly(cs *clients.Clients, ns, key, value string) {
	SetConfigMapValueDirectly(cs, ns, FeatureFlagsConfigMap, key, value)
}

// SetConfigMapValueDirectly writes key=value into the named ConfigMap by
// hand, bypassing the TektonConfig CR. Drift tests use this to prove the
// operator reverts manual changes to ConfigMaps it owns.
func SetConfigMapValueDirectly(cs *clients.Clients, ns, name, key, value string) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := cs.KubeClient.Kube.CoreV1().ConfigMaps(ns).Get(
			context.TODO(), name, metav1.GetOptions{})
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
		"failed to set %s=%q directly on ConfigMap %s/%s", key, value, ns, name)
	log.Printf("Hand-edited ConfigMap %s/%s: %s=%q (bypassing TektonConfig)", ns, name, key, value)
}

// ── Artifact storage configuration via spec.pipeline.options.configMaps ──

// GetArtifactStorageData reads the data of the config-artifact-storage entry
// from spec.pipeline.options.configMaps on the TektonConfig CR. Returns nil
// when the entry is not configured.
func GetArtifactStorageData(cs *clients.Clients) map[string]string {
	tc, err := cs.TektonConfig().Get(
		context.TODO(), store.GetCRNames().TektonConfig, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to get TektonConfig")
	cm, ok := tc.Spec.Pipeline.Options.ConfigMaps[ArtifactStorageConfigMap]
	if !ok {
		return nil
	}
	return cm.Data
}

// SetArtifactStorage configures the config-artifact-storage ConfigMap via
// spec.pipeline.options.configMaps on the TektonConfig CR and waits for the
// operator to reconcile. The given data REPLACES the entry's previous data
// (any earlier entry is removed first), so each call fully determines the
// ConfigMap contents and tests do not inherit keys from earlier calls.
func SetArtifactStorage(cs *clients.Clients, data map[string]string) {
	// JSON merge patch would merge the data maps key by key; remove the
	// whole entry first to get replace semantics.
	resetArtifactStorageOption(cs)
	setArtifactStorageOption(cs, data)
	EnsureTektonConfigStatusInstalled(cs.TektonConfig(), store.GetCRNames())
}

// ResetArtifactStorage removes the config-artifact-storage entry from
// spec.pipeline.options.configMaps and waits for the operator to reconcile
// (which removes the ConfigMap the entry had created).
func ResetArtifactStorage(cs *clients.Clients) {
	resetArtifactStorageOption(cs)
	EnsureTektonConfigStatusInstalled(cs.TektonConfig(), store.GetCRNames())
}

func resetArtifactStorageOption(cs *clients.Clients) {
	patchTektonConfig(cs, fmt.Sprintf(
		`{"spec":{"pipeline":{"options":{"configMaps":{"%s":null}}}}}`,
		ArtifactStorageConfigMap))
}

func setArtifactStorageOption(cs *clients.Clients, data map[string]string) {
	payload := map[string]interface{}{
		"spec": map[string]interface{}{
			"pipeline": map[string]interface{}{
				"options": map[string]interface{}{
					"configMaps": map[string]interface{}{
						ArtifactStorageConfigMap: map[string]interface{}{"data": data},
					},
				},
			},
		},
	}
	patchBytes, err := json.Marshal(payload)
	Expect(err).NotTo(HaveOccurred(), "failed to marshal artifact storage patch")
	patchTektonConfig(cs, string(patchBytes))
}

// ── TaskRun artifact status assertions ────────────────────────────────────
//
// The artifacts API is not yet in the pipeline version this repo depends on,
// so status is read through oc and parsed into the local types below.

// ArtifactValue is the recorded value of an artifact output in TaskRun
// status (the subset used by assertions).
type ArtifactValue struct {
	Digest map[string]string `json:"digest"`
	Inline string            `json:"inline,omitempty"`
	Size   int64             `json:"size,omitempty"`
	URI    string            `json:"uri,omitempty"`
	Ref    *ArtifactRef      `json:"ref,omitempty"`
}

// ArtifactRef is the backend reference recorded for an uploaded artifact.
type ArtifactRef struct {
	Backend     string `json:"backend"`
	Location    string `json:"location"`
	ContentType string `json:"contentType"`
}

// ArtifactOutput is one artifact output recorded in TaskRun status.
type ArtifactOutput struct {
	Name    string          `json:"name"`
	Subject bool            `json:"subject,omitempty"`
	Values  []ArtifactValue `json:"values"`
}

// GetTaskRunArtifactOutputs returns the artifact outputs recorded in the
// TaskRun's status.
func GetTaskRunArtifactOutputs(ns, taskrunName string) []ArtifactOutput {
	result := cmd.Run("oc", "get", "taskrun", taskrunName, "-n", ns,
		"-o", "jsonpath={.status.artifacts.outputs}")
	out := strings.TrimSpace(result.Stdout())
	Expect(out).NotTo(BeEmpty(),
		"taskrun %s/%s has no artifact outputs recorded", ns, taskrunName)
	var outputs []ArtifactOutput
	Expect(json.Unmarshal([]byte(out), &outputs)).To(Succeed(),
		"failed to parse artifact outputs of taskrun %s/%s: %s", ns, taskrunName, out)
	return outputs
}

func findArtifactOutput(outputs []ArtifactOutput, name string) *ArtifactOutput {
	for i := range outputs {
		if outputs[i].Name == name {
			return &outputs[i]
		}
	}
	return nil
}

// GetTaskRunArtifactOutput returns one artifact output recorded in the
// TaskRun's status, failing the test when it is not recorded at all.
func GetTaskRunArtifactOutput(ns, taskrunName, artifactName string) ArtifactOutput {
	output := findArtifactOutput(GetTaskRunArtifactOutputs(ns, taskrunName), artifactName)
	Expect(output).NotTo(BeNil(),
		"artifact %q not recorded on taskrun %s/%s", artifactName, ns, taskrunName)
	return *output
}

// AssertArtifactInlined asserts the artifact was stored inline in the TaskRun
// status. NOTE: the inline threshold applies to the base64-encoded size of
// the gzip-compressed artifact envelope, so fixtures exercising the upload
// path must use incompressible (random) data.
func AssertArtifactInlined(ns, taskrunName, artifactName string) {
	output := findArtifactOutput(GetTaskRunArtifactOutputs(ns, taskrunName), artifactName)
	Expect(output).NotTo(BeNil(),
		"artifact %q not recorded on taskrun %s/%s", artifactName, ns, taskrunName)
	Expect(output.Values).NotTo(BeEmpty(),
		"artifact %q on taskrun %s/%s has no values", artifactName, ns, taskrunName)
	Expect(output.Values[0].Inline).NotTo(BeEmpty(),
		"artifact %q on taskrun %s/%s was not stored inline", artifactName, ns, taskrunName)
}

// AssertArtifactUploadedToOCI asserts the artifact was uploaded to the OCI
// backend: a ref with backend=oci and a registry URI are recorded in status.
func AssertArtifactUploadedToOCI(ns, taskrunName, artifactName string) {
	output := findArtifactOutput(GetTaskRunArtifactOutputs(ns, taskrunName), artifactName)
	Expect(output).NotTo(BeNil(),
		"artifact %q not recorded on taskrun %s/%s", artifactName, ns, taskrunName)
	Expect(output.Values).NotTo(BeEmpty(),
		"artifact %q on taskrun %s/%s has no values", artifactName, ns, taskrunName)
	value := output.Values[0]
	Expect(value.Ref).NotTo(BeNil(),
		"artifact %q on taskrun %s/%s has no backend ref (not uploaded)", artifactName, ns, taskrunName)
	Expect(value.Ref.Backend).To(Equal("oci"),
		"artifact %q on taskrun %s/%s was not uploaded to the oci backend", artifactName, ns, taskrunName)
	Expect(value.URI).NotTo(BeEmpty(),
		"artifact %q on taskrun %s/%s has no registry uri", artifactName, ns, taskrunName)
}

// AssertTaskRunLogsContain polls the TaskRun's pod logs (all containers)
// until the given substring appears.
//
// TaskRun condition messages only carry the step exit code; the detailed
// artifact-transport errors (e.g. "no storage backend is configured") are
// printed by the entrypoint to the step container logs.
func AssertTaskRunLogsContain(ns, taskrunName, substring string) {
	err := wait.PollUntilContextTimeout(context.TODO(), config.APIRetry, config.APITimeout, true,
		func(context.Context) (bool, error) {
			podResult := cmd.Run("oc", "get", "taskrun", taskrunName, "-n", ns,
				"-o", "jsonpath={.status.podName}")
			pod := strings.TrimSpace(podResult.Stdout())
			if pod == "" {
				return false, nil
			}
			logsResult := cmd.Run("oc", "logs", pod, "-n", ns, "--all-containers")
			if strings.Contains(logsResult.Combined(), substring) {
				return true, nil
			}
			return false, nil
		})
	Expect(err).NotTo(HaveOccurred(),
		"logs of taskrun %s/%s do not contain %q", ns, taskrunName, substring)
}

// AssertPipelineRunFailureMessage polls the PipelineRun until its
// Succeeded=False condition message contains the given substring.
func AssertPipelineRunFailureMessage(ns, prName, substring string) {
	err := wait.PollUntilContextTimeout(context.TODO(), config.APIRetry, config.APITimeout, true,
		func(context.Context) (bool, error) {
			result := cmd.Run("oc", "get", "pipelinerun", prName, "-n", ns,
				"-o", `jsonpath={.status.conditions[?(@.type=="Succeeded")].message}`)
			if strings.Contains(result.Stdout(), substring) {
				return true, nil
			}
			return false, nil
		})
	Expect(err).NotTo(HaveOccurred(),
		"pipelinerun %s/%s failure message does not contain %q", ns, prName, substring)
}

// SkippedTask is one entry of a PipelineRun's status.skippedTasks (the
// subset used by assertions).
type SkippedTask struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// AssertPipelineRunSkippedTask polls the PipelineRun until its
// status.skippedTasks contains the given task with the given reason
// (e.g. "Artifacts were missing" for an unproduced artifact binding).
func AssertPipelineRunSkippedTask(ns, prName, taskName, reason string) {
	err := wait.PollUntilContextTimeout(context.TODO(), config.APIRetry, config.APITimeout, true,
		func(context.Context) (bool, error) {
			result := cmd.Run("oc", "get", "pipelinerun", prName, "-n", ns,
				"-o", "jsonpath={.status.skippedTasks}")
			out := strings.TrimSpace(result.Stdout())
			if out == "" {
				return false, nil
			}
			var skipped []SkippedTask
			if err := json.Unmarshal([]byte(out), &skipped); err != nil {
				return false, nil
			}
			for _, st := range skipped {
				if st.Name == taskName {
					Expect(st.Reason).To(Equal(reason),
						"pipelinerun %s/%s skipped task %q with reason %q, want %q",
						ns, prName, taskName, st.Reason, reason)
					return true, nil
				}
			}
			return false, nil
		})
	Expect(err).NotTo(HaveOccurred(),
		"pipelinerun %s/%s does not report task %q in skippedTasks", ns, prName, taskName)
}

// AssertPipelineTaskHasNoTaskRun polls until it is certain no TaskRun was
// created for the pipeline task: a task the reconciler refused to schedule
// (e.g. a consumer whose artifact input was never produced) has no TaskRun
// at all, so the label selector must stay empty.
func AssertPipelineTaskHasNoTaskRun(ns, prName, taskName string) {
	err := wait.PollUntilContextTimeout(context.TODO(), config.APIRetry, config.APITimeout, true,
		func(context.Context) (bool, error) {
			result := cmd.Run("oc", "get", "taskrun", "-n", ns,
				"-l", fmt.Sprintf("tekton.dev/pipelineRun=%s,tekton.dev/pipelineTask=%s", prName, taskName),
				"-o", "jsonpath={.items[*].metadata.name}")
			if strings.TrimSpace(result.Stdout()) == "" {
				return true, nil
			}
			return false, fmt.Errorf("taskrun %q was created for pipeline task %q of pipelinerun %s/%s, but none was expected",
				result.Stdout(), taskName, ns, prName)
		})
	Expect(err).NotTo(HaveOccurred(),
		"a taskrun exists for pipeline task %q of pipelinerun %s/%s", taskName, ns, prName)
}
