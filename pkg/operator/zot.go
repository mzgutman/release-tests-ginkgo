package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/gomega" //nolint:revive,staticcheck // dot import is idiomatic for Gomega

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/clients"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/config"
)

const (
	// ZotName is the name of the in-cluster Zot registry Deployment/Service.
	ZotName = "zot"

	// ZotPort is the port the Zot registry serves plain HTTP on; artifact
	// storage pointed at it must set insecure: "true".
	ZotPort = 5000

	// zotVersion is the pinned upstream Zot release. Per-architecture
	// images are published for linux/amd64 and linux/arm64 only.
	zotVersion = "v2.1.24"

	// referrersTimeout bounds the wait for the OCI referrers API to list a
	// companion artifact. Referrer attachment happens in the reconcile that
	// marks the PipelineRun succeeded, so the referrer is normally there by
	// the time the run turns green; a short dedicated timeout keeps a
	// failing (pre-fix) run from stalling the suite for the full
	// config.APITimeout.
	referrersTimeout = 2 * time.Minute
)

// ZotImage returns the Zot image for the given Go architecture, or "" when
// Zot does not publish one (s390x, ppc64le — specs depending on Zot must
// skip).
func ZotImage(arch string) string {
	switch arch {
	case "amd64", "arm64":
		return fmt.Sprintf("ghcr.io/project-zot/zot-linux-%s:%s", arch, zotVersion)
	default:
		return ""
	}
}

// ZotHost returns the in-cluster address of the Zot registry deployed in ns.
func ZotHost(ns string) string {
	return fmt.Sprintf("%s.%s.svc.cluster.local:%d", ZotName, ns, ZotPort)
}

// DeployZot deploys an in-cluster Zot registry in ns, waits for it to become
// ready, and returns a cleanup removing the Deployment and Service. Zot is a
// lightweight registry implementing the full OCI distribution spec v1.1 —
// including the referrers API — which the plain docker registry does not
// support, so referrers linkage can only be verified against it.
//
// The data directory is an emptyDir mounted at the storage root of the
// image's baked configuration (/var/lib/registry): OpenShift's restricted
// SCC assigns the pod an arbitrary UID, so the container-local directory
// would not be writable there.
func DeployZot(cs *clients.Clients, ns string) func() {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: ZotName},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": ZotName},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": ZotName},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  ZotName,
						Image: ZotImage(runtime.GOARCH),
						Ports: []corev1.ContainerPort{{
							Name:          ZotName,
							ContainerPort: ZotPort,
						}},
						// Zot is ready to serve as soon as the OCI
						// distribution endpoint responds; pod availability
						// alone would let a crash-looping registry count
						// as ready.
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/v2/",
									Port: intstr.FromInt32(ZotPort),
								},
							},
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "data",
							MountPath: "/var/lib/registry",
						}},
					}},
					Volumes: []corev1.Volume{{
						Name: "data",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
					}},
				},
			},
		},
	}

	_, err := cs.KubeClient.Kube.AppsV1().Deployments(ns).Create(
		context.TODO(), deployment, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create the Zot Deployment in %s", ns)

	cleanup := func() {
		_ = cs.KubeClient.Kube.CoreV1().Services(ns).Delete(
			context.TODO(), ZotName, metav1.DeleteOptions{})
		_ = cs.KubeClient.Kube.AppsV1().Deployments(ns).Delete(
			context.TODO(), ZotName, metav1.DeleteOptions{})
	}

	// If the readiness wait or the Service creation below fails (Expect
	// panics), remove what was already created: a failed setup must not
	// leak resources into the shared cluster.
	defer func() {
		if r := recover(); r != nil {
			cleanup()
			panic(r)
		}
	}()

	err = wait.PollUntilContextTimeout(cs.Ctx, config.APIRetry, config.APITimeout, true,
		func(context.Context) (bool, error) {
			d, err := cs.KubeClient.Kube.AppsV1().Deployments(ns).Get(
				context.TODO(), ZotName, metav1.GetOptions{})
			if err != nil {
				log.Printf("Waiting for Zot Deployment in %s: %v", ns, err)
				return false, nil
			}
			replicas := int32(1)
			if d.Spec.Replicas != nil {
				replicas = *d.Spec.Replicas
			}
			return d.Status.ReadyReplicas == replicas, nil
		})
	Expect(err).NotTo(HaveOccurred(), "the Zot Deployment in %s never became ready", ns)

	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: ZotName},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: ZotName, Port: ZotPort}},
			Selector: map[string]string{
				"app": ZotName,
			},
		},
	}
	_, err = cs.KubeClient.Kube.CoreV1().Services(ns).Create(
		context.TODO(), service, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create the Zot Service in %s", ns)

	return cleanup
}

// ── OCI referrers API ──────────────────────────────────────────────────────

// OCIReferrer mirrors one descriptor of the OCI distribution spec v1.1
// referrers endpoint response.
type OCIReferrer struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations"`
}

type ociReferrersResponse struct {
	Manifests []OCIReferrer `json:"manifests"`
}

// OCIManifest mirrors the parts of an OCI image manifest the referrer
// assertions need: the Tekton annotations and the subject linkage.
type OCIManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	Annotations   map[string]string `json:"annotations"`
	Subject       *OCIReferrer      `json:"subject"`
}

// SplitArtifactURI splits an uploaded artifact's registry reference
// "<host>/<repo>@sha256:<manifest digest>" into the repository path (as used
// in /v2/ URLs) and the manifest digest. The referrers API is keyed on the
// MANIFEST digest from the URI, not the content digest recorded in the
// artifact's status values.
func SplitArtifactURI(uri string) (repo, digest string) {
	at := strings.LastIndex(uri, "@sha256:")
	Expect(at).NotTo(Equal(-1), "artifact uri %q is not digest-addressed", uri)
	slash := strings.Index(uri, "/")
	Expect(slash).NotTo(Equal(-1), "artifact uri %q has no repository path", uri)
	Expect(slash < at).To(BeTrue(), "artifact uri %q has no repository path", uri)
	return uri[slash+1 : at], uri[at+1:]
}

// PollArtifactReferrers queries the Zot referrers API through the API
// server's service proxy until it returns a non-empty referrer list for the
// subject, and returns it.
func PollArtifactReferrers(cs *clients.Clients, ns, repo, subjectDigest string) []OCIReferrer {
	var referrers []OCIReferrer
	path := fmt.Sprintf("/v2/%s/referrers/%s", repo, subjectDigest)
	err := wait.PollUntilContextTimeout(cs.Ctx, config.APIRetry, referrersTimeout, true,
		func(context.Context) (bool, error) {
			raw, err := zotProxyGet(cs, ns, path)
			if err != nil {
				log.Printf("Waiting for referrers %s: %v", path, err)
				return false, nil
			}
			var resp ociReferrersResponse
			if err := json.Unmarshal(raw, &resp); err != nil {
				log.Printf("Waiting for referrers %s: bad response %q: %v", path, raw, err)
				return false, nil
			}
			if len(resp.Manifests) == 0 {
				return false, nil
			}
			referrers = resp.Manifests
			return true, nil
		})
	Expect(err).NotTo(HaveOccurred(),
		"no referrers returned for %s within %s (check controller logs for \"Failed to attach artifact referrers\")",
		path, referrersTimeout)
	return referrers
}

// GetReferrerManifest fetches one referrer's manifest from Zot through the
// API server's service proxy.
func GetReferrerManifest(cs *clients.Clients, ns, repo, digest string) OCIManifest {
	raw, err := zotProxyGet(cs, ns, fmt.Sprintf("/v2/%s/manifests/%s", repo, digest))
	Expect(err).NotTo(HaveOccurred(), "failed to fetch referrer manifest %s", digest)
	var manifest OCIManifest
	Expect(json.Unmarshal(raw, &manifest)).To(Succeed(),
		"failed to parse referrer manifest %s: %s", digest, raw)
	return manifest
}

// zotProxyGet issues a GET against the Zot service through the API server's
// service proxy, so specs work from outside the cluster without
// port-forwarding (the zot.<ns> DNS name only resolves in-cluster).
func zotProxyGet(cs *clients.Clients, ns, path string) ([]byte, error) {
	return cs.KubeClient.Kube.CoreV1().Services(ns).ProxyGet(
		"http", ZotName, "5000", path, nil).DoRaw(cs.Ctx)
}
