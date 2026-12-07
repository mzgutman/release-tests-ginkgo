package operator_test

import (
	"log"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck // dot import is idiomatic for Ginkgo
	. "github.com/onsi/gomega"    //nolint:revive,staticcheck // dot import is idiomatic for Gomega

	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/cmd"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/config"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/operator"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/pipelines"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/store"
)

// Feature-gate lifecycle tests for the artifacts API (SRVKP-14335, TEP-0192/0193).
//
// These tests exercise the operator path only: the TektonConfig CR is the
// single input, and the feature-flags ConfigMap plus admission behavior are
// the observed outputs. The artifacts API behavior itself is covered by
// upstream tektoncd/pipeline e2e tests; pipeline runs here are just an
// observable effect of a config change.
//
// Requires an operator that supports spec.pipeline.enable-artifacts
// (tektoncd/operator#4569). Against an operator without it, TC02 fails at
// the patch step with a CRD validation error.
var _ = Describe("Artifacts API feature gate via TektonConfig: PIPELINES-46",
	Serial, Ordered, ContinueOnFailure, Label("e2e", "operator", "admin", "artifacts"), func() {

		var originalGate string

		BeforeAll(func() {
			lastNamespace = config.TargetNamespace
			operator.EnsureTektonConfigStatusInstalled(
				sharedClients.TektonConfig(), store.GetCRNames())

			originalGate = operator.GetEnableArtifacts()
			log.Printf("Saved original spec.pipeline.enable-artifacts: %q", originalGate)

			DeferCleanup(func() {
				log.Printf("Restoring spec.pipeline.enable-artifacts to %q", originalGate)
				switch originalGate {
				case "true":
					operator.SetEnableArtifacts(sharedClients, true)
				case "false":
					operator.SetEnableArtifacts(sharedClients, false)
				default: // unset before the suite: remove the field again
					operator.ResetEnableArtifacts(sharedClients)
				}
			})
		})

		// ── Gate off (default state) ───────────────────────────────────────────

		It("TC01: default gate is off: feature-flags has enable-artifacts=false and artifact declarations are rejected: PIPELINES-46-TC01",
			Label("artifacts", "gate-off"), func() {

				// Return the CR to its default state (field unset) so the suite is
				// deterministic even on a cluster where a previous run left the gate on.
				operator.ResetEnableArtifacts(sharedClients)

				// The operator propagates the default to the feature-flags ConfigMap:
				// an unset spec field is written as "false".
				operator.AssertFeatureFlagsValue(sharedClients, config.TargetNamespace,
					operator.EnableArtifactsKey, "false", config.APITimeout)

				// While the gate is off, the API server rejects objects declaring
				// artifacts at admission, with an error naming the feature gate.
				assertArtifactsTaskRejected()
			})

		// ── Gate on ────────────────────────────────────────────────────────────

		It("TC02: enabling via spec.pipeline.enable-artifacts updates feature-flags and lets reference-artifact pipelines run: PIPELINES-46-TC02",
			Label("artifacts", "gate-on"), func() {

				operator.SetEnableArtifacts(sharedClients, true)
				operator.AssertFeatureFlagsValue(sharedClients, config.TargetNamespace,
					operator.EnableArtifactsKey, "true", config.APITimeout)

				// A reference-artifact pipeline needs no storage, so it succeeds as
				// soon as the gate is on — an observable effect of the config change.
				oc.Create("testdata/artifacts-api/reference-artifact-pipeline.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-reference-pipelinerun", "successful", store.Namespace())
			})

		// ── Round-trip through the update path ─────────────────────────────────

		It("TC03: disabling again restores the feature-gate rejection: PIPELINES-46-TC03",
			Label("artifacts", "gate-off"), func() {

				operator.SetEnableArtifacts(sharedClients, false)
				operator.AssertFeatureFlagsValue(sharedClients, config.TargetNamespace,
					operator.EnableArtifactsKey, "false", config.APITimeout)

				assertArtifactsTaskRejected()
			})

		// ── Drift: the operator owns the ConfigMap ─────────────────────────────

		It("TC04: hand-edited feature-flags is reverted by the operator: PIPELINES-46-TC04",
			Label("artifacts", "drift"), func() {

				// Establish a known desired state through the CR.
				operator.SetEnableArtifacts(sharedClients, true)
				operator.AssertFeatureFlagsValue(sharedClients, config.TargetNamespace,
					operator.EnableArtifactsKey, "true", config.APITimeout)

				// Bypass the CR and flip the ConfigMap by hand.
				operator.SetFeatureFlagsValueDirectly(sharedClients, config.TargetNamespace,
					operator.EnableArtifactsKey, "false")

				// The operator must revert the drift on its next reconcile. NOTE: how
				// fast this happens depends on what triggers reconciliation (CM watch
				// vs resync period); this test doubles as a probe of that behavior.
				// If it turns out the operator only reconciles on CR changes, this
				// spec needs revisiting (e.g. trigger a reconcile and then assert).
				operator.AssertFeatureFlagsValue(sharedClients, config.TargetNamespace,
					operator.EnableArtifactsKey, "true", config.APITimeout)
			})
	})

// assertArtifactsTaskRejected verifies that creating a Task with artifacts
// declarations fails at admission while the enable-artifacts gate is off.
func assertArtifactsTaskRejected() {
	result := cmd.Run("oc", "create", "-f",
		config.Path("testdata/artifacts-api/task-with-artifacts.yaml"),
		"-n", store.Namespace())
	Expect(result.ExitCode).NotTo(Equal(0),
		"creating a task with artifact declarations should be rejected while enable-artifacts is off, but succeeded")
	Expect(result.Stderr()).To(ContainSubstring(operator.EnableArtifactsKey),
		"expected the rejection to mention %q, got: %s",
		operator.EnableArtifactsKey, result.Stderr())
}
