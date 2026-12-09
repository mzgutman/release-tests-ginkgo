package operator_test

import (
	"log"
	"os"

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

// Storage configuration tests for the artifacts API (SRVKP-14335 Phase 2).
//
// These exercise the config-artifact-storage ConfigMap path: the CM is
// managed through spec.pipeline.options.configMaps on the TektonConfig CR —
// the operator's generic passthrough, which creates the CM even though it is
// not part of the base manifest. The pipeline-side behavior of all fixtures
// was validated against a live artifacts-enabled cluster.
//
// TC05 and TC06 need an OCI registry reachable from the cluster:
//
//	TEST_ARTIFACTS_OCI_REPOSITORY  base repository, e.g. "registry:5000/tekton-artifacts"
//	TEST_ARTIFACTS_OCI_INSECURE    set to "true" for plain-HTTP dev registries
//
// On p12n the registry choice is still open (see the SRVKP-14335 test plan);
// with the variable unset those two specs skip rather than fail.
var _ = Describe("Artifacts storage configuration via TektonConfig: PIPELINES-46",
	Serial, Ordered, ContinueOnFailure, Label("e2e", "operator", "admin", "artifacts"), func() {

		var (
			savedGate    string
			savedStorage map[string]string
		)

		BeforeAll(func() {
			lastNamespace = config.TargetNamespace
			operator.EnsureTektonConfigStatusInstalled(
				sharedClients.TektonConfig(), store.GetCRNames())

			savedGate = operator.GetEnableArtifacts()
			savedStorage = operator.GetArtifactStorageData(sharedClients)
			log.Printf("Saved original enable-artifacts: %q, storage options: %v",
				savedGate, savedStorage)

			// storage tests require the gate on; force a real transition so
			// the operator rewrites feature-flags even if the CR already
			// says true and the ConfigMap was drifted by an earlier run
			operator.SetEnableArtifactsReliably(sharedClients, true)

			DeferCleanup(func() {
				log.Printf("Restoring enable-artifacts to %q, storage options to %v",
					savedGate, savedStorage)
				switch savedGate {
				case "true":
					operator.SetEnableArtifacts(sharedClients, true)
				case "false":
					operator.SetEnableArtifacts(sharedClients, false)
				default: // unset before the suite: remove the field again
					operator.ResetEnableArtifacts(sharedClients)
				}
				if savedStorage == nil {
					operator.ResetArtifactStorage(sharedClients)
				} else {
					operator.SetArtifactStorage(sharedClients, savedStorage)
				}
			})
		})

		// configureStorage applies the given storage data through TektonConfig
		// and waits until the ConfigMap reflects every key (replace semantics:
		// earlier keys do not survive).
		configureStorage := func(data map[string]string) {
			operator.SetArtifactStorage(sharedClients, data)
			for k, v := range data {
				operator.AssertArtifactStorageValue(sharedClients, k, v)
			}
		}

		// ociRepository returns the registry configured for the run, or skips
		// the spec when none is available.
		ociRepository := func() string {
			repo := os.Getenv("TEST_ARTIFACTS_OCI_REPOSITORY")
			if repo == "" {
				Skip("TEST_ARTIFACTS_OCI_REPOSITORY is not set: no OCI registry " +
					"available for artifact storage (p12n registry choice TBD)")
			}
			return repo
		}

		// storageData builds the storage config for a given repository; an
		// empty repository yields the half-configured state (no backend).
		storageData := func(repo string, inlineThreshold string) map[string]string {
			data := map[string]string{
				"enabled":          "true",
				"backend":          "oci",
				"inline-threshold": inlineThreshold,
			}
			if repo != "" {
				data["oci-repository"] = repo
			}
			if os.Getenv("TEST_ARTIFACTS_OCI_INSECURE") == "true" {
				data["insecure"] = "true"
			}
			return data
		}

		// ── End-to-end storage round trip ──────────────────────────────────

		It("TC05: storage configured via options.configMaps → content artifacts upload and pass between tasks: PIPELINES-46-TC05",
			Label("artifacts", "storage"), func() {

				// inline-threshold 0: everything goes to the OCI backend
				configureStorage(storageData(ociRepository(), "0"))

				// produce → upload → consume fetches back by digest: a
				// successful run is the end-to-end proof that the blob
				// reached the registry
				oc.Create("testdata/artifacts-api/content-binding-pipeline.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-binding-pipelinerun", "successful", store.Namespace())
				operator.AssertArtifactUploadedToOCI(store.Namespace(),
					"artifacts-binding-pipelinerun-produce", "data")
			})

		// ── Inline-threshold routing ───────────────────────────────────────

		It("TC06: inline-threshold routes small artifacts inline and incompressible ones to OCI: PIPELINES-46-TC06",
			Label("artifacts", "storage"), func() {

				configureStorage(storageData(ociRepository(), "512"))

				oc.Create("testdata/artifacts-api/content-random-pipeline.yaml")
				oc.Create("testdata/artifacts-api/content-random-run-tc06.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-random-pipelinerun", "successful", store.Namespace())

				// the threshold applies to the base64 size of the gzipped
				// artifact envelope; see the fixture's incompressibility note
				operator.AssertArtifactInlined(store.Namespace(),
					"artifacts-random-pipelinerun-produce-random", "small-data")
				operator.AssertArtifactUploadedToOCI(store.Namespace(),
					"artifacts-random-pipelinerun-produce-random", "big-random")
			})

		// ── Drift: the operator owns the storage ConfigMap ─────────────────

		It("TC07: hand-edited config-artifact-storage is reverted by the operator: PIPELINES-46-TC07",
			Label("artifacts", "drift"), func() {

				// any operator-owned storage config proves the revert; no
				// registry needed
				configureStorage(map[string]string{
					"enabled":          "true",
					"backend":          "oci",
					"inline-threshold": "512",
				})

				operator.SetConfigMapValueDirectly(sharedClients, config.TargetNamespace,
					operator.ArtifactStorageConfigMap, "enabled", "false")

				// same caveat as the feature-flags drift test: revert timing
				// depends on what triggers reconciliation
				operator.AssertArtifactStorageValue(sharedClients, "enabled", "true")
			})

		// ── Storage disabled ───────────────────────────────────────────────

		It("TC08: gate on + storage disabled → content binding rejected at admission: PIPELINES-46-TC08",
			Label("artifacts", "storage"), func() {

				// "storage disabled" means enabled=false AND
				// inline-threshold=0 with no oci-repository: a nonzero
				// threshold counts as inline storage being available and
				// bindings are accepted then
				configureStorage(map[string]string{
					"enabled":          "false",
					"inline-threshold": "0",
				})

				result := cmd.Run("oc", "create", "-f",
					config.Path("testdata/artifacts-api/binding-reject-pipeline.yaml"),
					"-n", store.Namespace())
				Expect(result.ExitCode).NotTo(Equal(0),
					"creating a pipeline with a content binding should be rejected while storage is disabled, but succeeded")
				Expect(result.Stderr()).To(ContainSubstring("content storage is disabled"),
					"expected a storage-disabled admission error, got: %s", result.Stderr())
			})

		// ── Half-configured storage ────────────────────────────────────────

		It("TC09: storage enabled without oci-repository → large content artifact fails, small one still inlined: PIPELINES-46-TC09",
			Label("artifacts", "storage"), func() {

				configureStorage(map[string]string{
					"enabled":          "true",
					"backend":          "oci",
					"inline-threshold": "512",
				})

				// Apply: the pipeline may already exist when TC06 ran (or not,
				// when TC06 skipped for lack of a registry)
				oc.Apply("testdata/artifacts-api/content-random-pipeline.yaml")
				oc.Create("testdata/artifacts-api/content-random-run-tc09.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-random-run-tc09", "failed", store.Namespace())

				// the condition message only carries the exit code; the
				// detailed backend error is in the step container logs
				operator.AssertTaskRunLogsContain(store.Namespace(),
					"artifacts-random-run-tc09-produce-random", "no storage backend is configured")
				operator.AssertArtifactInlined(store.Namespace(),
					"artifacts-random-run-tc09-produce-random", "small-data")
			})
	})

// Unproduced-from: binding scenario tests for the artifacts API (SRVKP-16006,
// fixed by vdemeester/tektoncd-pipeline#446).
//
// A producer task completes successfully but does not emit its declared
// reference artifact; a consumer task binds that artifact with from:. The
// consumer must not run silently without the artifact (the old behavior):
// by default the PipelineRun fails runtime validation naming the missing
// artifact, and the consumer is skipped with reason "Artifacts were
// missing" when it opts in with onError: continue or when it is a final
// task. Reference artifacts need no storage, so only the feature gate is
// required.
var _ = Describe("Artifacts unproduced-from: binding scenarios: PIPELINES-46",
	Serial, Ordered, ContinueOnFailure, Label("e2e", "operator", "admin", "artifacts"), func() {

		var savedGate string

		BeforeAll(func() {
			lastNamespace = config.TargetNamespace
			operator.EnsureTektonConfigStatusInstalled(
				sharedClients.TektonConfig(), store.GetCRNames())

			savedGate = operator.GetEnableArtifacts()
			log.Printf("Saved original spec.pipeline.enable-artifacts: %q", savedGate)

			// the artifacts API must be enabled for the bindings to be
			// admitted; force a real transition so the operator rewrites
			// feature-flags even if the CR already says true
			operator.SetEnableArtifactsReliably(sharedClients, true)

			DeferCleanup(func() {
				log.Printf("Restoring spec.pipeline.enable-artifacts to %q", savedGate)
				switch savedGate {
				case "true":
					operator.SetEnableArtifacts(sharedClients, true)
				case "false":
					operator.SetEnableArtifacts(sharedClients, false)
				default: // unset before the suite: remove the field again
					operator.ResetEnableArtifacts(sharedClients)
				}
			})
		})

		// ── Default: fail the PipelineRun ─────────────────────────────────

		It("TC10: producer succeeds without emitting a bound artifact → consumer is not run and the PipelineRun fails validation: PIPELINES-46-TC10",
			Label("artifacts", "binding"), func() {

				// every spec applies its own fixtures (idempotent): with
				// ContinueOnFailure a preceding spec may never have run
				oc.Apply("testdata/artifacts-api/unproduced-from-pipelines.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-unproduced-fail-pipelinerun", "failed", store.Namespace())

				// the failure names the missing artifact
				operator.AssertPipelineRunFailureMessage(store.Namespace(),
					"artifacts-unproduced-fail-pipelinerun", `did not emit the artifact "image"`)

				// the consumer must never run
				operator.AssertPipelineTaskHasNoTaskRun(store.Namespace(),
					"artifacts-unproduced-fail-pipelinerun", "consume")
			})

		// ── Lenient: onError: continue skips the consumer ─────────────────

		It("TC11: consumer with onError: continue is skipped with reason 'Artifacts were missing' and the PipelineRun succeeds: PIPELINES-46-TC11",
			Label("artifacts", "binding"), func() {

				oc.Apply("testdata/artifacts-api/unproduced-from-pipelines.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-unproduced-continue-pipelinerun", "successful", store.Namespace())

				operator.AssertPipelineRunSkippedTask(store.Namespace(),
					"artifacts-unproduced-continue-pipelinerun", "consume", "Artifacts were missing")
				operator.AssertPipelineTaskHasNoTaskRun(store.Namespace(),
					"artifacts-unproduced-continue-pipelinerun", "consume")
			})

		// ── Lenient: a final task binding the missing artifact ────────────

		It("TC12: final task binding an unproduced artifact is skipped and the PipelineRun succeeds: PIPELINES-46-TC12",
			Label("artifacts", "binding"), func() {

				oc.Apply("testdata/artifacts-api/unproduced-from-pipelines.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-unproduced-finally-pipelinerun", "successful", store.Namespace())

				operator.AssertPipelineRunSkippedTask(store.Namespace(),
					"artifacts-unproduced-finally-pipelinerun", "verify", "Artifacts were missing")
				operator.AssertPipelineTaskHasNoTaskRun(store.Namespace(),
					"artifacts-unproduced-finally-pipelinerun", "verify")
			})
	})

// StepAction artifact type-inheritance scenario (SRVKP-16004, fixed by
// vdemeester/tektoncd-pipeline#447).
//
// A Task surfaces a StepAction's reference output via value: without
// repeating type: reference — the TEP-0192 form, where the type is
// inherited from the StepAction. The fix persists the inherited type so
// the entrypoint records the reference artifact; pre-fix the artifact was
// silently dropped from the TaskRun status while the run still succeeded.
// Reference artifacts only, so no storage is required.
var _ = Describe("Artifacts StepAction output inheritance: PIPELINES-46",
	Serial, Ordered, ContinueOnFailure, Label("e2e", "operator", "admin", "artifacts"), func() {

		var savedGate string

		BeforeAll(func() {
			lastNamespace = config.TargetNamespace
			operator.EnsureTektonConfigStatusInstalled(
				sharedClients.TektonConfig(), store.GetCRNames())

			savedGate = operator.GetEnableArtifacts()
			log.Printf("Saved original spec.pipeline.enable-artifacts: %q", savedGate)

			// the artifacts API must be enabled for the StepAction
			// declarations to be admitted; force a real transition so the
			// operator rewrites feature-flags even if the CR already says true
			operator.SetEnableArtifactsReliably(sharedClients, true)

			DeferCleanup(func() {
				log.Printf("Restoring spec.pipeline.enable-artifacts to %q", savedGate)
				switch savedGate {
				case "true":
					operator.SetEnableArtifacts(sharedClients, true)
				case "false":
					operator.SetEnableArtifacts(sharedClients, false)
				default: // unset before the suite: remove the field again
					operator.ResetEnableArtifacts(sharedClients)
				}
			})
		})

		// the URI the StepAction step writes; the digest is parsed from it
		const stepActionWantURI = "registry.example.com/myapp@sha256:2222222222222222222222222222222222222222222222222222222222222222"

		It("TC13: Task surfacing a StepAction reference output without repeating the type records the artifact: PIPELINES-46-TC13",
			Label("artifacts", "stepaction"), func() {

				oc.Apply("testdata/artifacts-api/stepaction-inheritance.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-stepaction-pipelinerun", "successful", store.Namespace())

				// the surfaced reference artifact must be recorded —
				// with the URI the step wrote, the digest parsed from it,
				// and the task-level subject policy
				output := operator.GetTaskRunArtifactOutput(store.Namespace(),
					"artifacts-stepaction-pipelinerun-push", "image")
				Expect(output.Subject).To(BeTrue(),
					"expected the surfaced reference artifact to be a subject, got %+v", output)
				Expect(output.Values).To(HaveLen(1),
					"expected exactly one recorded value, got %+v", output.Values)
				Expect(output.Values[0].URI).To(Equal(stepActionWantURI),
					"expected the surfaced reference artifact URI to match the one the step wrote")
				Expect(output.Values[0].Digest["sha256"]).To(Equal(
					"2222222222222222222222222222222222222222222222222222222222222222"),
					"expected the digest to be parsed from the URI")
			})
	})
