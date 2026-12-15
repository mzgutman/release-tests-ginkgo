package tlsscanner

import (
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/cmd"
)

// fipsEnabledPath is the kernel file that reports FIPS mode.
// Overridable in tests.
var fipsEnabledPath = "/proc/sys/crypto/fips_enabled"

// lookupEnv is os.LookupEnv, overridable in tests.
var lookupEnv = os.LookupEnv

// fipsExecTimeout is the client-side limit for one oc exec of the FIPS file.
// oc --request-timeout is shorter so a stalled stream returns oc's own error
// before this deadline. The cmd helper's default timeout kills oc and leaves
// ExitCode 0 with empty output, which must not be read as a successful cat.
const fipsExecTimeout = 20 * time.Second

// fipsReadAttempts is how many times to exec before giving up.
const fipsReadAttempts = 3

// fipsRetryDelay waits between failed exec attempts. Overridable in tests.
var fipsRetryDelay = 2 * time.Second

// readPodFIPS reads fipsEnabledPath from a container. Overridable in tests.
var readPodFIPS = func(namespace, pod, container string) (string, error) {
	start := time.Now()
	result := cmd.RunIncreasedTimeout(fipsExecTimeout,
		"oc", "--request-timeout=15s", "exec", "-n", namespace, pod, "-c", container, "--",
		"/bin/sh", "-c", "cat "+fipsEnabledPath)
	return interpretFIPSExec(namespace, pod, result.ExitCode, result.Timeout,
		result.Stdout(), result.Stderr(), time.Since(start))
}

// interpretFIPSExec turns one oc exec result into the file contents.
// A timeout is an error even when the exit code is still 0.
func interpretFIPSExec(namespace, pod string, exitCode int, timedOut bool, stdout, stderr string, elapsed time.Duration) (string, error) {
	stdout = strings.TrimSpace(stdout)
	stderr = strings.TrimSpace(stderr)
	log.Printf("oc exec %s/%s fips: exit=%d timeout=%v elapsed=%s stdout=%q stderr=%q",
		namespace, pod, exitCode, timedOut, elapsed.Round(time.Millisecond), stdout, stderr)
	if timedOut {
		return "", fmt.Errorf("oc exec %s/%s timed out after %s: stdout=%q stderr=%q",
			namespace, pod, elapsed.Round(time.Millisecond), stdout, stderr)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("oc exec %s/%s exit %d: stdout=%q stderr=%q",
			namespace, pod, exitCode, stdout, stderr)
	}
	return stdout, nil
}

// FIPSEnabled reports whether this process is running on a FIPS node.
// Detection matches the OpenShift Pipelines operator console plugin:
//
//  1. FIPS_ENABLED, when set (1/true/yes or 0/false/no)
//  2. /proc/sys/crypto/fips_enabled ("1" on, "0" off)
//
// Unknown status is treated as FIPS. The TLS suite uses this only when the
// scanner pod's flag cannot be read. The ginkgo process may be outside the
// cluster under test.
func FIPSEnabled() bool {
	if v, ok := lookupEnv("FIPS_ENABLED"); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes":
			return true
		case "0", "false", "no":
			return false
		}
		return true
	}
	data, err := os.ReadFile(fipsEnabledPath)
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(data)) != "0"
}

// ScannerPodFIPS reads /proc/sys/crypto/fips_enabled inside the scanner pod.
// That pod runs on the cluster under test. ok is false when the file cannot
// be read or its contents are neither 0 nor 1.
func ScannerPodFIPS(podName string) (enabled bool, ok bool) {
	var lastErr error
	for attempt := 1; attempt <= fipsReadAttempts; attempt++ {
		out, err := readPodFIPS(ScannerNamespace, podName, scannerContainerName)
		if err == nil {
			switch strings.TrimSpace(out) {
			case "1":
				log.Printf("scanner pod %s fips_enabled=1", podName)
				return true, true
			case "0":
				log.Printf("scanner pod %s fips_enabled=0", podName)
				return false, true
			default:
				err = fmt.Errorf("fips_enabled=%q is not 0 or 1", strings.TrimSpace(out))
			}
		}
		lastErr = err
		log.Printf("scanner pod %s FIPS read attempt %d/%d failed: %v",
			podName, attempt, fipsReadAttempts, err)
		if attempt < fipsReadAttempts {
			time.Sleep(fipsRetryDelay)
		}
	}
	log.Printf("could not read FIPS from scanner pod %s: %v", podName, lastErr)
	return false, false
}
