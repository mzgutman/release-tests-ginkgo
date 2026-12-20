// Authenticated registry helpers for the artifacts storage suite: deploy a
// Docker registry requiring basic auth, and create the credential secrets
// the two supported levels (cluster-wide fixed-name secret in the target
// namespace, namespace-local ServiceAccount imagePullSecrets) use to
// authenticate artifact push and pull.

package operator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	. "github.com/onsi/gomega" //nolint:revive,staticcheck // dot import is idiomatic for Gomega

	"golang.org/x/crypto/bcrypt"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/clients"
	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/config"
)

const (
	// AuthRegistryImage is the Docker registry image serving htpasswd basic
	// auth (multi-arch).
	AuthRegistryImage = "docker.io/library/registry:2"

	// AuthRegistryPort is the port the registry serves plain HTTP on;
	// artifact storage pointed at it must set insecure: "true".
	AuthRegistryPort = 5000

	// ArtifactRegistryCredentialsSecret is the fixed secret name the
	// controller reads from the target (system) namespace for cluster-wide
	// artifact registry credentials. Arbitrary names are not accepted.
	ArtifactRegistryCredentialsSecret = "tekton-artifact-registry-credentials"
)

// DeployAuthRegistry deploys a registry requiring basic auth (bcrypt
// htpasswd) into ns and returns its in-cluster host. Only the given
// username/password can push to or pull from it; anything else fails with
// 401 — including the artifact transport, which is what makes the
// credentials tests self-evidencing. The returned func tears the registry
// down.
func DeployAuthRegistry(cs *clients.Clients, ns, name, username, password string) func() {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	Expect(err).NotTo(HaveOccurred(), "failed to hash the registry password")

	htpasswd := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + "-auth"},
		Data:       map[string][]byte{"htpasswd": []byte(username + ":" + string(hash))},
	}
	_, err = cs.KubeClient.Kube.CoreV1().Secrets(ns).Create(
		context.TODO(), htpasswd, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create the htpasswd secret in %s", ns)

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": name},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": name},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  name,
						Image: AuthRegistryImage,
						Env: []corev1.EnvVar{
							{Name: "REGISTRY_AUTH", Value: "htpasswd"},
							{Name: "REGISTRY_AUTH_HTPASSWD_REALM", Value: "Registry Realm"},
							{Name: "REGISTRY_AUTH_HTPASSWD_PATH", Value: "/auth/htpasswd"},
						},
						Ports: []corev1.ContainerPort{{
							// port names are capped at 15 chars, so the
							// deployment name cannot be reused here
							Name:          "registry",
							ContainerPort: AuthRegistryPort,
						}},
						// No readiness probe: with htpasswd auth enabled an
						// unauthenticated probe GET /v2/ answers 401, which
						// Kubernetes would count as failure forever. The
						// readiness wait below settles for a running pod; a
						// crash-looping registry surfaces immediately as a
						// connection error in the runs that follow.
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "auth",
							MountPath: "/auth",
							ReadOnly:  true,
						}},
					}},
					Volumes: []corev1.Volume{{
						Name: "auth",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								SecretName: name + "-auth",
							},
						},
					}},
				},
			},
		},
	}
	_, err = cs.KubeClient.Kube.AppsV1().Deployments(ns).Create(
		context.TODO(), deployment, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create the auth registry Deployment in %s", ns)

	cleanup := func() {
		_ = cs.KubeClient.Kube.CoreV1().Services(ns).Delete(
			context.TODO(), name, metav1.DeleteOptions{})
		_ = cs.KubeClient.Kube.AppsV1().Deployments(ns).Delete(
			context.TODO(), name, metav1.DeleteOptions{})
		_ = cs.KubeClient.Kube.CoreV1().Secrets(ns).Delete(
			context.TODO(), name+"-auth", metav1.DeleteOptions{})
	}

	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				Name: "registry",
				Port: AuthRegistryPort,
			}},
			Selector: map[string]string{"app": name},
		},
	}
	_, err = cs.KubeClient.Kube.CoreV1().Services(ns).Create(
		context.TODO(), service, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create the auth registry Service in %s", ns)

	err = wait.PollUntilContextTimeout(context.TODO(), config.APIRetry, config.APITimeout, true,
		func(ctx context.Context) (bool, error) {
			d, err := cs.KubeClient.Kube.AppsV1().Deployments(ns).Get(
				ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, nil
			}
			return d.Status.ReadyReplicas == 1, nil
		})
	Expect(err).NotTo(HaveOccurred(), "auth registry Deployment %s/%s never became ready", ns, name)

	return cleanup
}

// CreateRegistryCredentialsSecret creates a kubernetes.io/dockerconfigjson
// Secret carrying the given registry credentials and returns a cleanup
// func deleting it. Use for both levels: the cluster-wide fixed-name
// secret (ns = config.TargetNamespace) and the namespace-local secret
// linked to a ServiceAccount's imagePullSecrets.
func CreateRegistryCredentialsSecret(cs *clients.Clients, ns, name, host, username, password string) func() {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: authDockerConfigJSON(host, username, password),
		},
	}
	_, err := cs.KubeClient.Kube.CoreV1().Secrets(ns).Create(
		context.TODO(), secret, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create registry credentials secret %s/%s", ns, name)

	return func() {
		_ = cs.KubeClient.Kube.CoreV1().Secrets(ns).Delete(
			context.TODO(), name, metav1.DeleteOptions{})
	}
}

// DeleteRegistryCredentialsSecret removes the named credentials secret if
// present. The namespace-level credentials path is only reached when the
// cluster-wide fixed-name secret does not exist, so tests exercising it
// must first guarantee its absence.
func DeleteRegistryCredentialsSecret(cs *clients.Clients, ns, name string) {
	_ = cs.KubeClient.Kube.CoreV1().Secrets(ns).Delete(
		context.TODO(), name, metav1.DeleteOptions{})
}

// AttachImagePullSecret links secretName to the ServiceAccount's
// imagePullSecrets so the pod builder resolves it as the namespace-level
// artifact registry credentials.
func AttachImagePullSecret(cs *clients.Clients, ns, saName, secretName string) {
	sa, err := cs.KubeClient.Kube.CoreV1().ServiceAccounts(ns).Get(
		context.TODO(), saName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to get ServiceAccount %s/%s", ns, saName)
	sa.ImagePullSecrets = append(sa.ImagePullSecrets, corev1.LocalObjectReference{
		Name: secretName,
	})
	_, err = cs.KubeClient.Kube.CoreV1().ServiceAccounts(ns).Update(
		context.TODO(), sa, metav1.UpdateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to attach %q to ServiceAccount %s/%s", secretName, ns, saName)
}

// dockerConfigJSON renders a .dockerconfigjson payload for the given
// registry host and credentials.
func authDockerConfigJSON(host, username, password string) []byte {
	cfg := map[string]any{
		"auths": map[string]any{
			host: map[string]string{
				"username": username,
				"password": password,
				"auth":     base64.StdEncoding.EncodeToString([]byte(username + ":" + password)),
			},
		},
	}
	data, err := json.Marshal(cfg)
	Expect(err).NotTo(HaveOccurred(), "failed to render dockerconfigjson for %s", host)
	return data
}

// AuthRegistryHost returns the in-cluster host of a registry deployed by
// DeployAuthRegistry.
func AuthRegistryHost(ns, name string) string {
	return fmt.Sprintf("%s.%s.svc.cluster.local:%d", name, ns, AuthRegistryPort)
}
