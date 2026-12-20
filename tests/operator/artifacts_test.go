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
var _ = Describe("Artifacts API feature gate via TektonConfig: PIPELINES-47",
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

		It("TC01: default gate is off: feature-flags has enable-artifacts=false and artifact declarations are rejected: PIPELINES-47-TC01",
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

		It("TC02: enabling via spec.pipeline.enable-artifacts updates feature-flags and lets reference-artifact pipelines run: PIPELINES-47-TC02",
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

		It("TC03: disabling again restores the feature-gate rejection: PIPELINES-47-TC03",
			Label("artifacts", "gate-off"), func() {

				// establish the enabled state first, so the disable
				// transition is a real one even when TC02 is filtered out
				// or failed earlier (ContinueOnFailure)
				operator.SetEnableArtifactsReliably(sharedClients, true)

				operator.SetEnableArtifacts(sharedClients, false)
				operator.AssertFeatureFlagsValue(sharedClients, config.TargetNamespace,
					operator.EnableArtifactsKey, "false", config.APITimeout)

				assertArtifactsTaskRejected()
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
var _ = Describe("Artifacts storage configuration via TektonConfig: PIPELINES-47",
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

			// storage tests require the gate on; force a real transition so
			// the operator rewrites feature-flags even if the CR already
			// says true and the ConfigMap was drifted by an earlier run
			operator.SetEnableArtifactsReliably(sharedClients, true)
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

		It("TC05: storage configured via options.configMaps → content artifacts upload and pass between tasks: PIPELINES-47-TC05",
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

		It("TC06: inline-threshold routes small artifacts inline and incompressible ones to OCI: PIPELINES-47-TC06",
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

		// ── Storage disabled ───────────────────────────────────────────────

		It("TC08: gate on + storage disabled → content binding rejected at admission: PIPELINES-47-TC08",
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

		It("TC09: storage enabled without oci-repository → large content artifact fails, small one still inlined: PIPELINES-47-TC09",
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

		// ── Termination-message overflow ─────────────────────────────────

		It("TC17: inline artifact sharing the termination message with a large task result overflows to OCI: PIPELINES-47-TC17",
			Label("artifacts", "storage"), func() {

				// The artifact (~0.5 KB, incompressible, ~836 B base64) is
				// below the inline threshold (capped at 1024 by config
				// validation — values above it are rejected wholesale and the
				// controller silently falls back to defaults), so threshold
				// routing would inline it. But its inline value (~1 KB message
				// entry) shares the 4096-byte termination message with the
				// task's ~3.2 KB result: the combined message overflows, and
				// the entrypoint must fall back to the OCI backend for the
				// artifact instead of failing the run. Sizing arithmetic is
				// documented in the fixture.
				configureStorage(storageData(ociRepository(), "1024"))

				// Apply: keep the spec idempotent when TC06 already ran in
				// this namespace; the run itself is fresh per execution
				oc.Apply("testdata/artifacts-api/content-overflow-pipeline.yaml")
				oc.Create("testdata/artifacts-api/content-overflow-run-tc17.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-overflow-run-tc17", "successful", store.Namespace())

				// the overflow path fired (as opposed to plain threshold
				// routing): the entrypoint logs the fallback decision
				operator.AssertTaskRunLogsContain(store.Namespace(),
					"artifacts-overflow-run-tc17-produce-overflow", "falling back to backend")
				operator.AssertArtifactUploadedToOCI(store.Namespace(),
					"artifacts-overflow-run-tc17-produce-overflow", "sbom")
			})

		// ── Registry credentials: cluster and namespace levels ──────────

		It("TC18: cluster-level credentials secret authenticates artifact push and pull: PIPELINES-47-TC18",
			Label("artifacts", "storage"), func() {

				// Cluster-wide credentials live in a secret with a FIXED
				// name in the target (system) namespace — arbitrary names
				// are rejected by design, so a user cannot point the system
				// at arbitrary secrets. The registry requires basic auth, so
				// the negative control run proves the credentials matter:
				// a green run here cannot be vacuous.
				cleanup := operator.DeployAuthRegistry(sharedClients, store.Namespace(),
					"auth-registry", "artifact-user", "artifact-pass")
				DeferCleanup(cleanup)
				host := operator.AuthRegistryHost(store.Namespace(), "auth-registry")

				configureStorage(map[string]string{
					"enabled":          "true",
					"backend":          "oci",
					"inline-threshold": "0",
					"oci-repository":   host + "/artifacts",
					"insecure":         "true",
				})

				oc.Apply("testdata/artifacts-api/content-binding-pipeline.yaml")
				// the fixture embeds TC05's PipelineRun; drop it so only
				// this TC's own runs execute against the auth registry
				cmd.Run("oc", "delete", "pipelinerun", "artifacts-binding-pipelinerun",
					"-n", store.Namespace())

				// negative control: without credentials the registry rejects
				// the producer's upload
				oc.Create("testdata/artifacts-api/content-binding-run-tc18-nosecret.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-binding-run-tc18-nosecret", "failed", store.Namespace())
				operator.AssertTaskRunLogsContain(store.Namespace(),
					"artifacts-binding-run-tc18-nosecret-produce", "401")

				// cluster level: the fixed-name secret in the target
				// namespace; the controller mirrors it into each TaskRun's
				// namespace for the entrypoint's push and pull
				cleanup = operator.CreateRegistryCredentialsSecret(sharedClients,
					config.TargetNamespace, operator.ArtifactRegistryCredentialsSecret,
					host, "artifact-user", "artifact-pass")
				DeferCleanup(cleanup)

				oc.Create("testdata/artifacts-api/content-binding-run-tc18.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-binding-run-tc18", "successful", store.Namespace())
				operator.AssertArtifactUploadedToOCI(store.Namespace(),
					"artifacts-binding-run-tc18-produce", "data")
			})

		It("TC19: namespace-level ServiceAccount imagePullSecrets authenticate artifact push and pull: PIPELINES-47-TC19",
			Label("artifacts", "storage"), func() {

				// The namespace-level path is a fallback: the cluster-level
				// fixed-name secret takes precedence when it exists, so
				// guarantee its absence first (TC18's cleanup removes its
				// own secret; this is belt-and-braces for re-runs and
				// ContinueOnFailure ordering).
				operator.DeleteRegistryCredentialsSecret(sharedClients,
					config.TargetNamespace, operator.ArtifactRegistryCredentialsSecret)

				cleanup := operator.DeployAuthRegistry(sharedClients, store.Namespace(),
					"auth-registry-tc19", "ns-user", "ns-pass")
				DeferCleanup(cleanup)
				host := operator.AuthRegistryHost(store.Namespace(), "auth-registry-tc19")

				configureStorage(map[string]string{
					"enabled":          "true",
					"backend":          "oci",
					"inline-threshold": "0",
					"oci-repository":   host + "/artifacts",
					"insecure":         "true",
				})

				oc.Apply("testdata/artifacts-api/content-binding-pipeline.yaml")
				// the fixture embeds TC05's PipelineRun; drop it so only
				// this TC's own runs execute against the auth registry
				cmd.Run("oc", "delete", "pipelinerun", "artifacts-binding-pipelinerun",
					"-n", store.Namespace())

				// negative control: no cluster secret, no imagePullSecrets
				oc.Create("testdata/artifacts-api/content-binding-run-tc19-nosecret.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-binding-run-tc19-nosecret", "failed", store.Namespace())
				operator.AssertTaskRunLogsContain(store.Namespace(),
					"artifacts-binding-run-tc19-nosecret-produce", "401")

				// namespace level: dockerconfigjson secret in the run's own
				// namespace, linked to the default ServiceAccount the runs
				// use; the pod builder resolves it as the credentials
				cleanup = operator.CreateRegistryCredentialsSecret(sharedClients,
					store.Namespace(), "tc19-registry-creds", host, "ns-user", "ns-pass")
				DeferCleanup(cleanup)
				operator.AttachImagePullSecret(sharedClients, store.Namespace(),
					"default", "tc19-registry-creds")

				oc.Create("testdata/artifacts-api/content-binding-run-tc19.yaml")
				pipelines.ValidatePipelineRun(sharedClients,
					"artifacts-binding-run-tc19", "successful", store.Namespace())
				operator.AssertArtifactUploadedToOCI(store.Namespace(),
					"artifacts-binding-run-tc19-produce", "data")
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
var _ = Describe("Artifacts unproduced-from: binding scenarios: PIPELINES-47",
	Serial, Ordered, ContinueOnFailure, Label("e2e", "operator", "admin", "artifacts"), func() {

		var savedGate string

		BeforeAll(func() {
			lastNamespace = config.TargetNamespace
			operator.EnsureTektonConfigStatusInstalled(
				sharedClients.TektonConfig(), store.GetCRNames())

			savedGate = operator.GetEnableArtifacts()
			log.Printf("Saved original spec.pipeline.enable-artifacts: %q", savedGate)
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

			// the artifacts API must be enabled for the bindings to be
			// admitted; force a real transition so the operator rewrites
			// feature-flags even if the CR already says true
			operator.SetEnableArtifactsReliably(sharedClients, true)
		})

		// ── Default: fail the PipelineRun ─────────────────────────────────

		It("TC10: producer succeeds without emitting a bound artifact → consumer is not run and the PipelineRun fails validation: PIPELINES-47-TC10",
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

		It("TC11: consumer with onError: continue is skipped with reason 'Artifacts were missing' and the PipelineRun succeeds: PIPELINES-47-TC11",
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

		It("TC12: final task binding an unproduced artifact is skipped and the PipelineRun succeeds: PIPELINES-47-TC12",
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
var _ = Describe("Artifacts StepAction output inheritance: PIPELINES-47",
	Serial, Ordered, ContinueOnFailure, Label("e2e", "operator", "admin", "artifacts"), func() {

		var savedGate string

		BeforeAll(func() {
			lastNamespace = config.TargetNamespace
			operator.EnsureTektonConfigStatusInstalled(
				sharedClients.TektonConfig(), store.GetCRNames())

			savedGate = operator.GetEnableArtifacts()
			log.Printf("Saved original spec.pipeline.enable-artifacts: %q", savedGate)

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

			// the artifacts API must be enabled for the StepAction
			// declarations to be admitted; force a real transition so the
			// operator rewrites feature-flags even if the CR already says true
			operator.SetEnableArtifactsReliably(sharedClients, true)
		})

		// the URI the StepAction step writes; the digest is parsed from it
		const stepActionWantURI = "registry.example.com/myapp@sha256:2222222222222222222222222222222222222222222222222222222222222222"

		It("TC13: Task surfacing a StepAction reference output without repeating the type records the artifact: PIPELINES-47-TC13",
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
