package tlsscanner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFIPSEnabled(t *testing.T) {
	origPath := fipsEnabledPath
	origLookup := lookupEnv
	t.Cleanup(func() {
		fipsEnabledPath = origPath
		lookupEnv = origLookup
	})

	writeProc := func(t *testing.T, contents string) {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "fips_enabled")
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
		fipsEnabledPath = path
	}

	t.Run("env overrides proc", func(t *testing.T) {
		writeProc(t, "0")
		lookupEnv = func(key string) (string, bool) {
			if key == "FIPS_ENABLED" {
				return "1", true
			}
			return "", false
		}
		if !FIPSEnabled() {
			t.Fatal("FIPS_ENABLED=1 should win over proc 0")
		}
	})

	t.Run("env false", func(t *testing.T) {
		writeProc(t, "1")
		lookupEnv = func(string) (string, bool) { return "false", true }
		if FIPSEnabled() {
			t.Fatal("FIPS_ENABLED=false should be off")
		}
	})

	t.Run("unparseable env is FIPS", func(t *testing.T) {
		lookupEnv = func(string) (string, bool) { return "maybe", true }
		if !FIPSEnabled() {
			t.Fatal("unparseable FIPS_ENABLED should be treated as FIPS")
		}
	})

	t.Run("proc 0", func(t *testing.T) {
		lookupEnv = func(string) (string, bool) { return "", false }
		writeProc(t, "0\n")
		if FIPSEnabled() {
			t.Fatal("proc 0 should be off")
		}
	})

	t.Run("proc 1", func(t *testing.T) {
		lookupEnv = func(string) (string, bool) { return "", false }
		writeProc(t, "1\n")
		if !FIPSEnabled() {
			t.Fatal("proc 1 should be on")
		}
	})

	t.Run("missing proc is FIPS", func(t *testing.T) {
		lookupEnv = func(string) (string, bool) { return "", false }
		fipsEnabledPath = filepath.Join(t.TempDir(), "missing")
		if !FIPSEnabled() {
			t.Fatal("missing proc file should be treated as FIPS")
		}
	})
}

func TestInterpretFIPSExec(t *testing.T) {
	out, err := interpretFIPSExec("tls-scanner", "pod", 0, true, "", "", 20*time.Second)
	if err == nil || out != "" || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout must be an error, got out=%q err=%v", out, err)
	}

	out, err = interpretFIPSExec("tls-scanner", "pod", 1, false, "", "executable file not found", time.Second)
	if err == nil || !strings.Contains(err.Error(), "exit 1") || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("nonzero exit must keep stderr, got out=%q err=%v", out, err)
	}

	out, err = interpretFIPSExec("tls-scanner", "pod", 0, false, "1\n", "", 50*time.Millisecond)
	if err != nil || out != "1" {
		t.Fatalf("got out=%q err=%v", out, err)
	}
}

func TestScannerPodFIPS(t *testing.T) {
	orig := readPodFIPS
	origDelay := fipsRetryDelay
	fipsRetryDelay = 0
	t.Cleanup(func() {
		readPodFIPS = orig
		fipsRetryDelay = origDelay
	})

	t.Run("pod reports 1", func(t *testing.T) {
		readPodFIPS = func(namespace, pod, container string) (string, error) {
			if namespace != ScannerNamespace || pod != "scanner-pod" || container != scannerContainerName {
				t.Fatalf("unexpected exec target %s/%s %s", namespace, pod, container)
			}
			return "1\n", nil
		}
		enabled, ok := ScannerPodFIPS("scanner-pod")
		if !ok || !enabled {
			t.Fatalf("got enabled=%v ok=%v", enabled, ok)
		}
	})

	t.Run("pod reports 0", func(t *testing.T) {
		readPodFIPS = func(string, string, string) (string, error) { return "0\n", nil }
		enabled, ok := ScannerPodFIPS("scanner-pod")
		if !ok || enabled {
			t.Fatalf("got enabled=%v ok=%v", enabled, ok)
		}
	})

	t.Run("exec failure", func(t *testing.T) {
		readPodFIPS = func(string, string, string) (string, error) { return "", os.ErrPermission }
		enabled, ok := ScannerPodFIPS("scanner-pod")
		if ok || enabled {
			t.Fatalf("got enabled=%v ok=%v", enabled, ok)
		}
	})

	t.Run("unparseable output", func(t *testing.T) {
		readPodFIPS = func(string, string, string) (string, error) { return "maybe\n", nil }
		enabled, ok := ScannerPodFIPS("scanner-pod")
		if ok || enabled {
			t.Fatalf("got enabled=%v ok=%v", enabled, ok)
		}
	})
}
