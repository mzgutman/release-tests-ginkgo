// OCI referrers linkage tests for the artifacts API (SRVKP-14335,
// TEP-0192/0193; mediaType propagation fixed by
// vdemeester/tektoncd-pipeline#449, upstreamed via tektoncd/pipeline#11106).
//
// When a PipelineRun producing a subject artifact and companion artifacts
// succeeds, the PipelineRun reconciler links every companion to the subject
// in the OCI registry through referrer manifests (annotations
// org.opencontainers.image.artifact.type, tekton.dev/artifact.name, subject
// descriptor). The referrer's artifact type is the artifact's DECLARED
// mediaType, resolved from the resolved task spec:
//   - declared at task level → used as-is (TC14)
//   - omitted at task level for an output surfaced via
//     $(steps.<step>.artifacts.<name>) → inherited from the step
//     declaration (TC15)
//   - declared at both levels → the task level wins (TC16)
//
// Verifying the linkage requires a registry implementing the OCI
// distribution spec v1.1 referrers API: the suite deploys Zot in its
// namespace and points config-artifact-storage at it (through TektonConfig
// options.configMaps, like the storage suite). Zot publishes amd64/arm64
// images only, so the suite skips on other architectures.
//
// NOTE: these specs assert post-#449 behavior. Against a controller without
// the fix the referrer still appears but carries the default
// application/vnd.tekton.artifact.v1 instead of the declared media type, so
// all three fail — that is the expected red state.
package operator_test

import (
	"fmt"
	"log"
	"runtime"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck // dot import is idiomatic for Ginkgo
	. "github.com/onsi/gomega"    //nolint:revive,staticcheck // dot import is idiomatic for Gomega

	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/config"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/operator"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/pipelines"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/store"
)

const (
	// artifactTypeAnnotation is the referrer annotation carrying the
	// artifact's declared mediaType.
	artifactTypeAnnotation = "org.opencontainers.image.artifact.type"

	// artifactNameAnnotation is the referrer annotation naming the linked
	// companion artifact.
	artifactNameAnnotation = "tekton.dev/artifact.name"

	// stepMediaType and taskMediaType are deliberately distinct custom
	// types: which one reaches the referrer identifies the resolution
	// path unambiguously.
	stepMediaType = "application/x-release-tests.step+json"
	taskMediaType = "application/x-release-tests.task+json"
)

var _ = Describe("Artifacts OCI referrers linkage: PIPELINES-48",
	Serial, Ordered, ContinueOnFailure, Label("e2e", "operator", "admin", "artifacts"), func() {

		var (
			savedGate    string
			savedStorage map[string]string
		)

		BeforeAll(func() {
			if operator.ZotImage(runtime.GOARCH) == "" {
				Skip(fmt.Sprintf("no Zot image published for %s: referrers linkage cannot be verified",
					runtime.GOARCH))
			}

			lastNamespace = config.TargetNamespace
			operator.EnsureTektonConfigStatusInstalled(
				sharedClients.TektonConfig(), store.GetCRNames())

			savedGate = operator.GetEnableArtifacts()
			savedStorage = operator.GetArtifactStorageData(sharedClients)
			log.Printf("Saved original enable-artifacts: %q, storage options: %v",
				savedGate, savedStorage)

			// the artifacts API must be enabled; force a real transition so
			// the operator rewrites feature-flags even if the CR already
			// says true and the ConfigMap was drifted by an earlier run
			operator.SetEnableArtifactsReliably(sharedClients, true)

			// Zot registry in the suite's namespace; storage points at it.
			// Zot serves plain HTTP, hence insecure: "true"; the threshold
			// is 0 so content artifacts always reach the OCI backend.
			DeferCleanup(operator.DeployZot(sharedClients, store.Namespace()))

			repository := operator.ZotHost(store.Namespace()) + "/artifacts"
			operator.SetArtifactStorage(sharedClients, map[string]string{
				"enabled":          "true",
				"backend":          "oci",
				"oci-repository":   repository,
				"insecure":         "true",
				"inline-threshold": "0",
			})
			operator.AssertArtifactStorageValue(sharedClients, "oci-repository", repository)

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

		// subjectReferrer runs the given fixture's PipelineRun to success,
		// then returns the single referrer manifest linked to the subject
		// artifact ("image") recorded by its produce task, asserting the
		// subject linkage and the companion artifact name along the way.
		subjectReferrer := func(pipelineRun, taskRun, companion string) operator.OCIManifest {
			pipelines.ValidatePipelineRun(sharedClients,
				pipelineRun, "successful", store.Namespace())

			subject := operator.GetTaskRunArtifactOutput(store.Namespace(), taskRun, "image")
			Expect(subject.Subject).To(BeTrue(),
				"the image output must be declared a subject, got %+v", subject)
			Expect(subject.Values).To(HaveLen(1),
				"expected exactly one recorded value, got %+v", subject.Values)

			// the URI gives the repository and the MANIFEST digest the
			// referrers API is keyed on
			repo, digest := operator.SplitArtifactURI(subject.Values[0].URI)

			referrers := operator.PollArtifactReferrers(sharedClients,
				store.Namespace(), repo, digest)
			Expect(referrers).To(HaveLen(1),
				"expected exactly one referrer linked to the subject, got %+v", referrers)

			manifest := operator.GetReferrerManifest(sharedClients,
				store.Namespace(), repo, referrers[0].Digest)
			Expect(manifest.Subject).NotTo(BeNil(),
				"referrer manifest has no subject: %+v", manifest)
			Expect(manifest.Subject.Digest).To(Equal(digest),
				"referrer points at the wrong subject digest")
			Expect(manifest.Annotations[artifactNameAnnotation]).To(Equal(companion),
				"referrer does not name the companion artifact %q; annotations: %v",
				companion, manifest.Annotations)
			return manifest
		}

		// ── Task-level declared mediaType ───────────────────────────────

		It("TC14: task-declared mediaType reaches the referrer artifact.type annotation: PIPELINES-48-TC14",
			Label("artifacts", "referrers"), func() {

				oc.Create("testdata/artifacts-api/referrers-mediatype.yaml")
				manifest := subjectReferrer("artifacts-referrers-pipelinerun",
					"artifacts-referrers-pipelinerun-produce", "sbom")

				Expect(manifest.Annotations[artifactTypeAnnotation]).
					To(Equal("application/vnd.cyclonedx+json"),
						"the task-level declared mediaType must be propagated; annotations: %v",
						manifest.Annotations)
			})

		// ── Step-level inheritance ──────────────────────────────────────

		It("TC15: step-declared mediaType is inherited by a task output that declares none: PIPELINES-48-TC15",
			Label("artifacts", "referrers"), func() {

				oc.Create("testdata/artifacts-api/referrers-step-inheritance.yaml")
				manifest := subjectReferrer("artifacts-step-inherit-pipelinerun",
					"artifacts-step-inherit-pipelinerun-produce", "sbom")

				Expect(manifest.Annotations[artifactTypeAnnotation]).
					To(Equal(stepMediaType),
						"the step's declared mediaType must be inherited by the surfaced output; annotations: %v",
						manifest.Annotations)
			})

		// ── Task level wins over the step declaration ───────────────────

		It("TC16: task-declared mediaType wins over the step declaration: PIPELINES-48-TC16",
			Label("artifacts", "referrers"), func() {

				oc.Create("testdata/artifacts-api/referrers-task-wins.yaml")
				manifest := subjectReferrer("artifacts-task-wins-pipelinerun",
					"artifacts-task-wins-pipelinerun-produce", "sbom")

				Expect(manifest.Annotations[artifactTypeAnnotation]).
					To(Equal(taskMediaType),
						"the task-level declaration must win over the step's; annotations: %v",
						manifest.Annotations)
			})
	})
