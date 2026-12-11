package agy

import (
	"encoding/pem"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

func TestRunWithPathsWiresOAuthProxyEnvCleansCADirAndSkipsWithoutDummyRefresh(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	systemCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	systemCAPath := filepath.Join(t.TempDir(), "system-ca.crt")
	if err := os.WriteFile(systemCAPath, systemCA, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", systemCAPath)
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "http://stale-proxy:9999")
	t.Setenv("NO_PROXY", "corp.internal,127.0.0.1")

	dumpEnv := func(t *testing.T, tokenJSON string) map[string]string {
		t.Helper()
		stateRoot, instructions, skillsDir, onboarding := prepareSupervisorFixture(t)
		tokenPath := filepath.Join(stateRoot, loginFile)
		if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tokenPath, []byte(tokenJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		outFile := filepath.Join(t.TempDir(), "env.txt")
		script := `printf 'HTTPS_PROXY=%s\nhttps_proxy=%s\nSSL_CERT_FILE=%s\nNO_PROXY=%s\nCA_EXISTS=%s\n' ` +
			`"$HTTPS_PROXY" "$https_proxy" "$SSL_CERT_FILE" "$NO_PROXY" "$(test -f "$SSL_CERT_FILE" && echo yes || echo no)" > ` + shellQuote(outFile)
		if err := runWithPaths(t.Context(), harness.Options{}, "", runPaths{
			stateDir: stateRoot, instructionsPath: instructions, skillsPath: skillsDir, onboardingPath: onboarding,
			authURL: "http://127.0.0.1:1/harness/agy-auth", command: "sh", commandArgs: []string{"-c", script},
			hookBinary: "pact-agent", heartbeatInterval: time.Hour,
		}); err != nil {
			t.Fatalf("runWithPaths failed: %v", err)
		}
		raw, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		got := make(map[string]string)
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				got[k] = v
			}
		}
		return got
	}

	withDummy := dumpEnv(t, `{"auth_method":"consumer","token":{"access_token":"at","refresh_token":"pact-refresh-abc","expiry":"2099-01-01T00:00:00Z"}}`)
	if !strings.HasPrefix(withDummy["HTTPS_PROXY"], "http://127.0.0.1:") ||
		withDummy["https_proxy"] != withDummy["HTTPS_PROXY"] ||
		withDummy["CA_EXISTS"] != "yes" || withDummy["SSL_CERT_FILE"] == systemCAPath ||
		withDummy["NO_PROXY"] != "corp.internal,127.0.0.1,localhost,::1,host.docker.internal" {
		t.Fatalf("unexpected proxy child env: %+v", withDummy)
	}
	if _, err := os.Stat(filepath.Dir(withDummy["SSL_CERT_FILE"])); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("proxy caDir survived runWithPaths exit: %v", err)
	}

	withoutDummy := dumpEnv(t, `{"auth_method":"consumer","token":{"access_token":"at","expiry":"2099-01-01T00:00:00Z"}}`)
	if withoutDummy["HTTPS_PROXY"] != "" || withoutDummy["https_proxy"] != "http://stale-proxy:9999" ||
		withoutDummy["SSL_CERT_FILE"] != systemCAPath || withoutDummy["NO_PROXY"] != "corp.internal,127.0.0.1" {
		t.Fatalf("proxy modified env without dummy refresh_token: %+v", withoutDummy)
	}
}
