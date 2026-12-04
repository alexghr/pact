package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/docker"
)

func writeOnboardingFile(t *testing.T, harnessDir, content string) string {
	t.Helper()
	path := filepath.Join(harnessDir, onboardingFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func prepareSnapshots(ctx context.Context, harnessDir string, runRefresh func(context.Context, func(*docker.ContainerConfig)) error) (string, func() error, error) {
	var cfg docker.ContainerConfig
	cleanup, err := PrepareContainer(ctx, &cfg, "pact-state-test", harnessDir, runRefresh)
	if err != nil {
		return "", nil, err
	}
	tokenTarget := stateDir + "/" + loginFile
	for _, m := range cfg.Mounts {
		if m.Target == tokenTarget {
			return filepath.Dir(m.Source), cleanup, nil
		}
	}
	_ = cleanup()
	return "", nil, errors.New("PrepareContainer did not mount projected token")
}

func TestHostLoginSnapshotExcludesRenewableCredentials(t *testing.T) {
	harnessDir := filepath.Join(t.TempDir(), "agy")
	if err := os.MkdirAll(harnessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(harnessDir, "antigravity-oauth-token")
	original := []byte(`{"auth_method":"gcp","project_id":"project","user_tier":"standard-tier",
		"private":"host-only","token":{"access_token":"short-lived","expiry":"2099-03-04T12:00:00Z",
		"token_type":"Bearer","refresh_token":"host-only","future_credential":"host-only"}}`)
	if err := os.WriteFile(source, original, 0o600); err != nil {
		t.Fatal(err)
	}
	writeOnboardingFile(t, harnessDir, `{"enterpriseOnboardingComplete":true,"private":"host-only"}`)
	settings := []byte(`{"theme":"dark"}`)
	if err := os.WriteFile(filepath.Join(harnessDir, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}

	var refreshed atomic.Int32
	dir, cleanup, err := prepareSnapshots(t.Context(), harnessDir, func(context.Context, func(*docker.ContainerConfig)) error {
		refreshed.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	if refreshed.Load() != 0 {
		t.Fatal("fresh token triggered unnecessary refresh")
	}

	dirInfo, err := os.Stat(dir)
	if err != nil || dirInfo.Mode().Perm()&0o077 != 0 {
		t.Fatal("snapshot directory is not private")
	}
	tokenPath := filepath.Join(dir, "antigravity-oauth-token")
	info, err := os.Stat(tokenPath)
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatal("login snapshot is not private")
	}
	data, err := os.ReadFile(tokenPath)
	if err != nil || bytes.Contains(data, []byte("host-only")) {
		t.Fatal("snapshot is unreadable or leaked a host credential")
	}
	var saved struct {
		Method  string            `json:"auth_method"`
		Project string            `json:"project_id"`
		Tier    string            `json:"user_tier"`
		Token   map[string]string `json:"token"`
	}
	if err := json.Unmarshal(data, &saved); err != nil || saved.Method != "gcp" || saved.Project != "project" || saved.Tier != "standard-tier" ||
		saved.Token["access_token"] != "short-lived" || saved.Token["expiry"] != "2099-03-04T12:00:00Z" {
		t.Fatal("snapshot lost the account routing, access token or its native expiry")
	}

	onboardingSnapshot, err := os.ReadFile(filepath.Join(dir, "onboarding.json"))
	if err != nil || bytes.Contains(onboardingSnapshot, []byte("host-only")) {
		t.Fatalf("onboarding snapshot unreadable or leaked extra fields: %q, %v", onboardingSnapshot, err)
	}
	var savedOnboarding onboardingStatus
	if err := json.Unmarshal(onboardingSnapshot, &savedOnboarding); err != nil || !savedOnboarding.EnterpriseOnboardingComplete {
		t.Fatalf("unexpected onboarding snapshot: %s (%v)", onboardingSnapshot, err)
	}

	mirrored, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("settings.json not mirrored: %v", err)
	}
	var savedSettings struct {
		Theme             string   `json:"theme"`
		TrustedWorkspaces []string `json:"trustedWorkspaces"`
	}
	if err := json.Unmarshal(mirrored, &savedSettings); err != nil || savedSettings.Theme != "dark" ||
		!slices.Equal(savedSettings.TrustedWorkspaces, []string{workspaceDir}) {
		t.Fatalf("unexpected mirrored settings.json: %s (%v)", mirrored, err)
	}
	if data, err := os.ReadFile(filepath.Join(harnessDir, "settings.json")); err != nil || !bytes.Equal(data, settings) {
		t.Fatal("snapshot creation changed host settings.json")
	}
	if data, err := os.ReadFile(source); err != nil || !bytes.Equal(data, original) {
		t.Fatal("snapshot creation changed the host login")
	}
}

func TestSettingsSnapshotTrustsContainerWorkspace(t *testing.T) {
	cases := []struct {
		name        string
		hostJSON    string
		wantTrusted []string
		wantScheme  string
		wantErr     bool
	}{
		{
			name:        "missing settings",
			wantTrusted: []string{workspaceDir},
		},
		{
			name:        "appends workspace to existing trusted list",
			hostJSON:    `{"colorScheme":"tokyo night","trustedWorkspaces":["/other"]}`,
			wantTrusted: []string{"/other", workspaceDir},
			wantScheme:  "tokyo night",
		},
		{
			name:        "deduplicates already trusted workspace",
			hostJSON:    `{"trustedWorkspaces":["/home/pact/workspace"]}`,
			wantTrusted: []string{workspaceDir},
		},
		{
			name:     "invalid json fails closed",
			hostJSON: `{not json`,
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harnessDir := filepath.Join(t.TempDir(), "agy")
			if err := os.MkdirAll(harnessDir, 0o700); err != nil {
				t.Fatal(err)
			}
			token := `{"auth_method":"consumer","token":{"access_token":"ok","expiry":"2099-03-04T12:00:00Z"}}`
			if err := os.WriteFile(filepath.Join(harnessDir, "antigravity-oauth-token"), []byte(token), 0o600); err != nil {
				t.Fatal(err)
			}
			writeOnboardingFile(t, harnessDir, `{"consumerOnboardingComplete":true}`)
			if tc.hostJSON != "" {
				if err := os.WriteFile(filepath.Join(harnessDir, "settings.json"), []byte(tc.hostJSON), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			dir, cleanup, err := prepareSnapshots(t.Context(), harnessDir, func(context.Context, func(*docker.ContainerConfig)) error { return nil })
			if tc.wantErr {
				if err == nil {
					_ = cleanup()
					t.Fatal("invalid host settings unexpectedly succeeded")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cleanup() }()

			data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
			if err != nil {
				t.Fatal(err)
			}
			var parsed struct {
				ColorScheme       string   `json:"colorScheme"`
				TrustedWorkspaces []string `json:"trustedWorkspaces"`
			}
			if err := json.Unmarshal(data, &parsed); err != nil {
				t.Fatalf("decode mirrored settings: %v (%s)", err, data)
			}
			if !slices.Equal(parsed.TrustedWorkspaces, tc.wantTrusted) || parsed.ColorScheme != tc.wantScheme {
				t.Fatalf("mirrored settings = %+v, want scheme=%q trusted=%v", parsed, tc.wantScheme, tc.wantTrusted)
			}
		})
	}
}

func TestUnusableHostLoginFailsWithoutLeakingCredentials(t *testing.T) {
	for _, expiry := range []string{"private-value", "2020-01-01T00:00:00Z"} {
		harnessDir := filepath.Join(t.TempDir(), "agy")
		if err := os.MkdirAll(harnessDir, 0o700); err != nil {
			t.Fatal(err)
		}
		data := `{"auth_method":"consumer","token":{"access_token":"private-value","expiry":"` + expiry + `"}}`
		tokenPath := filepath.Join(harnessDir, "antigravity-oauth-token")
		if err := os.WriteFile(tokenPath, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		writeOnboardingFile(t, harnessDir, `{"consumerOnboardingComplete":true}`)
		if _, _, err := prepareSnapshots(t.Context(), harnessDir, func(context.Context, func(*docker.ContainerConfig)) error { return nil }); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatal("bad host login accepted or credential included in error")
		}
		if _, err := validateSetupLogin(tokenPath); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatal("bad setup login accepted or credential included in error")
		}
	}

	// Setup requires a refresh token in addition to a valid access token.
	noRefresh := filepath.Join(t.TempDir(), "login")
	if err := os.WriteFile(noRefresh, []byte(`{"auth_method":"consumer","token":{"access_token":"ok","expiry":"2099-01-01T00:00:00Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := validateSetupLogin(noRefresh); err == nil {
		t.Fatal("setup accepted login without refresh_token")
	}

	// Missing or mismatched onboarding state must fail closed before refreshing.
	for _, tc := range []struct {
		name       string
		loginJSON  string
		onboard    string
		writeState bool
	}{
		{
			name:      "missing onboarding",
			loginJSON: `{"auth_method":"consumer","token":{"access_token":"ok","refresh_token":"r","expiry":"2020-01-01T00:00:00Z"}}`,
		},
		{
			name:       "consumer state does not satisfy gcp login",
			loginJSON:  `{"auth_method":"gcp","project_id":"p","user_tier":"t","token":{"access_token":"ok","expiry":"2099-01-01T00:00:00Z"}}`,
			onboard:    `{"consumerOnboardingComplete":true}`,
			writeState: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harnessDir := filepath.Join(t.TempDir(), "agy")
			if err := os.MkdirAll(harnessDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(harnessDir, "antigravity-oauth-token"), []byte(tc.loginJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.writeState {
				writeOnboardingFile(t, harnessDir, tc.onboard)
			}
			var refreshed atomic.Int32
			if _, _, err := prepareSnapshots(t.Context(), harnessDir, func(context.Context, func(*docker.ContainerConfig)) error {
				refreshed.Add(1)
				return nil
			}); err == nil {
				t.Fatal("PrepareContainer accepted incomplete onboarding")
			}
			if refreshed.Load() != 0 {
				t.Fatal("incomplete onboarding triggered token refresh")
			}
		})
	}
}

func TestSetupValidatesOnboardingAndPreservesState(t *testing.T) {
	harnessDir := filepath.Join(t.TempDir(), "agy")
	tokenJSON := `{"auth_method":"consumer","token":{"access_token":"access","refresh_token":"refresh","expiry":"2099-01-01T00:00:00Z"}}`

	// Exiting after sign-in without finishing onboarding must fail while keeping
	// the secured token so rerunning pact setup agy can finish onboarding.
	err := Setup(t.Context(), harnessDir, func(_ context.Context, configure func(*docker.ContainerConfig)) error {
		var cfg docker.ContainerConfig
		configure(&cfg)
		if !slices.Contains(cfg.Command, "--settings") || !slices.Contains(cfg.Command, setupSettingsJSON) {
			t.Fatalf("setup command did not pre-trust container workspace: %v", cfg.Command)
		}
		if err := os.WriteFile(filepath.Join(harnessDir, "antigravity-oauth-token"), []byte(tokenJSON), 0o644); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(harnessDir, "log"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(harnessDir, "log", "cli.log"), []byte("tmp"), 0o644)
	})
	if err == nil {
		t.Fatal("Setup succeeded without completed onboarding")
	}
	info, statErr := os.Stat(filepath.Join(harnessDir, "antigravity-oauth-token"))
	if statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved token missing or not 0600 after incomplete onboarding: %v", statErr)
	}
	if _, err := os.Stat(filepath.Join(harnessDir, "log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Setup left transient log directory behind: %v", err)
	}

	// Completing onboarding succeeds, enforces 0600, preserves cache/onboarding.json
	// and settings.json, and removes other cache artifacts.
	err = Setup(t.Context(), harnessDir, func(context.Context, func(*docker.ContainerConfig)) error {
		if err := os.MkdirAll(filepath.Join(harnessDir, "cache"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(harnessDir, onboardingFile), []byte(`{"consumerOnboardingComplete":true}`), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(harnessDir, "cache", "projects.json"), []byte("tmp"), 0o644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(harnessDir, "settings.json"), []byte(`{"colorScheme":"dark"}`), 0o600)
	})
	if err != nil {
		t.Fatalf("Setup failed after completing onboarding: %v", err)
	}
	onboardInfo, err := os.Stat(filepath.Join(harnessDir, onboardingFile))
	if err != nil || onboardInfo.Mode().Perm() != 0o600 {
		t.Fatalf("onboarding.json missing or not 0600: %v", err)
	}
	if _, err := os.Stat(filepath.Join(harnessDir, "cache", "projects.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Setup did not clean transient cache artifact: %v", err)
	}
}

func TestStageOnboardingReplacesStaleStateAndFailsClosed(t *testing.T) {
	stateRoot := t.TempDir()
	snapshot := filepath.Join(t.TempDir(), "onboarding.json")
	want := []byte("{\"consumerOnboardingComplete\":true}\n")
	if err := os.WriteFile(snapshot, want, 0o600); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(stateRoot, "antigravity-cli", onboardingFile)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(`{"consumerOnboardingComplete":false}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := stageOnboarding(stateRoot, snapshot); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("staged onboarding = %q, %v; want %q", got, err, want)
	}
	if err := stageOnboarding(stateRoot, filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing onboarding snapshot unexpectedly succeeded")
	}
}

func TestCleanHarnessDirPreservesStateAndRemovesArtifacts(t *testing.T) {
	dir := t.TempDir()
	keep := []string{"auth.lock", "antigravity-oauth-token", "settings.json", onboardingFile}
	for _, rel := range keep {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{"log/cli.log", "conversations/c1.db", "brain/notes.md", "cache/projects.json", "cache/sub/tmp"} {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("tmp"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "history.jsonl"), []byte("tmp"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := cleanHarnessDir(dir); err != nil {
		t.Fatal(err)
	}
	for _, rel := range keep {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Fatalf("cleanHarnessDir removed %s: %v", rel, err)
		}
	}
	cacheEntries, err := os.ReadDir(filepath.Join(dir, "cache"))
	if err != nil || len(cacheEntries) != 1 || cacheEntries[0].Name() != "onboarding.json" {
		t.Fatalf("unexpected cache entries after cleanup: %v, %v", cacheEntries, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("unexpected remaining entries: %d", len(entries))
	}

	// Without onboarding.json, cache/ itself should be removed once cleaned.
	if err := os.Remove(filepath.Join(dir, onboardingFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cache", "projects.json"), []byte("tmp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanHarnessDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cache")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty cache directory remained: %v", err)
	}
}

func TestAuthLockSerializesRefreshAndHonorsFlock(t *testing.T) {
	harnessDir := filepath.Join(t.TempDir(), "agy")
	if err := os.MkdirAll(harnessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(harnessDir, "antigravity-oauth-token")
	expiring := time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339)
	initial := `{"auth_method":"consumer","token":{"access_token":"stale","refresh_token":"host-refresh","expiry":"` + expiring + `"}}`
	if err := os.WriteFile(tokenPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	writeOnboardingFile(t, harnessDir, `{"consumerOnboardingComplete":true}`)

	// While an external OS flock holds auth.lock, PrepareContainer must wait
	// and honor context cancellation without invoking runRefresh.
	extLock, err := os.OpenFile(filepath.Join(harnessDir, "auth.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(extLock.Fd()), syscall.LOCK_EX); err != nil {
		extLock.Close()
		t.Fatal(err)
	}
	var refreshCalls, activeRefreshes atomic.Int32
	blockedCtx, cancelBlocked := context.WithTimeout(t.Context(), 2*authLockRetry)
	defer cancelBlocked()
	var blockedCfg docker.ContainerConfig
	if cleanup, err := PrepareContainer(blockedCtx, &blockedCfg, "state-blocked", harnessDir, func(context.Context, func(*docker.ContainerConfig)) error {
		refreshCalls.Add(1)
		return nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		if cleanup != nil {
			_ = cleanup()
		}
		extLock.Close()
		t.Fatalf("contended PrepareContainer err = %v, want context.DeadlineExceeded", err)
	}
	if refreshCalls.Load() != 0 {
		extLock.Close()
		t.Fatal("PrepareContainer invoked refresh while external OS flock was held")
	}
	if err := extLock.Close(); err != nil {
		t.Fatal(err)
	}

	// Concurrent callers must serialize under OS flock and perform only one refresh.
	refreshEntered := make(chan struct{}, 2)
	releaseRefresh := make(chan struct{})
	runRefresh := func(_ context.Context, configure func(*docker.ContainerConfig)) error {
		var cfg docker.ContainerConfig
		configure(&cfg)
		if !slices.Equal(cfg.Command, []string{"agy", "usage"}) {
			return errors.New("unexpected refresh command")
		}
		if activeRefreshes.Add(1) != 1 {
			return errors.New("concurrent refreshes overlapped under auth.lock")
		}
		defer activeRefreshes.Add(-1)
		refreshCalls.Add(1)
		refreshEntered <- struct{}{}
		<-releaseRefresh

		// Transient artifacts created during refresh must be removed by cleanHarnessDir.
		if err := os.MkdirAll(filepath.Join(harnessDir, "log"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(harnessDir, "log", "refresh.log"), []byte("tmp"), 0o644); err != nil {
			return err
		}
		freshExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		fresh := `{"auth_method":"consumer","token":{"access_token":"fresh-token","refresh_token":"host-refresh","expiry":"` + freshExpiry + `"}}`
		return os.WriteFile(tokenPath, []byte(fresh), 0o600)
	}

	results := make(chan string, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Go(func() {
		dir, cleanup, err := prepareSnapshots(t.Context(), harnessDir, runRefresh)
		if err != nil {
			errs <- err
			return
		}
		t.Cleanup(func() { _ = cleanup() })
		results <- dir
	})

	select {
	case <-refreshEntered:
	case <-time.After(5 * time.Second):
		close(releaseRefresh)
		t.Fatal("first caller did not enter refresh")
	}

	// Probe auth.lock non-blockingly to prove PrepareContainer holds a real OS flock.
	probe, err := os.OpenFile(filepath.Join(harnessDir, "auth.lock"), os.O_RDWR, 0o600)
	if err != nil {
		close(releaseRefresh)
		t.Fatal(err)
	}
	probeErr := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	_ = probe.Close()
	if !errors.Is(probeErr, syscall.EWOULDBLOCK) && !errors.Is(probeErr, syscall.EAGAIN) {
		close(releaseRefresh)
		t.Fatalf("auth.lock was not locked during refresh: %v", probeErr)
	}

	// Start a second concurrent caller while the first holds auth.lock.
	wg.Go(func() {
		dir, cleanup, err := prepareSnapshots(t.Context(), harnessDir, runRefresh)
		if err != nil {
			errs <- err
			return
		}
		t.Cleanup(func() { _ = cleanup() })
		results <- dir
	})

	close(releaseRefresh)
	wg.Wait()
	close(errs)
	close(results)
	for err := range errs {
		t.Fatal(err)
	}

	if refreshCalls.Load() != 1 {
		t.Fatalf("refresh calls = %d, want 1", refreshCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(harnessDir, "log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("PrepareContainer left transient refresh artifacts behind: %v", err)
	}
	for dir := range results {
		data, err := os.ReadFile(filepath.Join(dir, "antigravity-oauth-token"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte("fresh-token")) || bytes.Contains(data, []byte("host-refresh")) {
			t.Fatalf("unexpected projected token: %s", data)
		}
	}
}

func TestRefreshPreservesContextCancellation(t *testing.T) {
	harnessDir := filepath.Join(t.TempDir(), "agy")
	if err := os.MkdirAll(harnessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	expiring := time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339)
	initial := `{"auth_method":"consumer","token":{"access_token":"stale","refresh_token":"host-refresh","expiry":"` + expiring + `"}}`
	if err := os.WriteFile(filepath.Join(harnessDir, "antigravity-oauth-token"), []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	writeOnboardingFile(t, harnessDir, `{"consumerOnboardingComplete":true}`)

	ctx, cancel := context.WithCancel(t.Context())
	var cfg docker.ContainerConfig
	_, err := PrepareContainer(ctx, &cfg, "state-cancel", harnessDir, func(runCtx context.Context, _ func(*docker.ContainerConfig)) error {
		cancel()
		return runCtx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled refresh err = %v, want context.Canceled", err)
	}
}

func TestLockAuthHonorsCancellationAndIsolatesDirectories(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "agy-a")
	dirB := filepath.Join(t.TempDir(), "agy-b")

	unlockA, err := lockAuth(t.Context(), dirA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unlockA() })

	// Locking an unrelated harness directory must not block on dirA.
	unlockB, err := lockAuth(t.Context(), dirB)
	if err != nil {
		t.Fatalf("unrelated harness dir failed to lock: %v", err)
	}
	if err := unlockB(); err != nil {
		t.Fatal(err)
	}

	// An already-cancelled context must fail immediately without acquiring the lock.
	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	if unlock, err := lockAuth(canceledCtx, dirA); !errors.Is(err, context.Canceled) {
		if unlock != nil {
			_ = unlock()
		}
		t.Fatalf("canceled lockAuth err = %v, want context.Canceled", err)
	}

	// Same-process contention on dirA must stay excluded and stop waiting when ctx expires.
	waitTimeout, cancelTimeout := context.WithTimeout(t.Context(), 2*authLockRetry)
	defer cancelTimeout()
	if unlock, err := lockAuth(waitTimeout, dirA); !errors.Is(err, context.DeadlineExceeded) {
		if unlock != nil {
			_ = unlock()
		}
		t.Fatalf("contended lockAuth err = %v, want context.DeadlineExceeded", err)
	}

	// Releasing dirA must unblock a waiting caller.
	releaseCtx, cancelRelease := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelRelease()
	acquired := make(chan func() error, 1)
	acquireErr := make(chan error, 1)
	go func() {
		unlock, err := lockAuth(releaseCtx, dirA)
		if err != nil {
			acquireErr <- err
			return
		}
		acquired <- unlock
	}()

	if err := unlockA(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-acquireErr:
		t.Fatalf("contending lockAuth failed after release: %v", err)
	case unlock2 := <-acquired:
		if err := unlock2(); err != nil {
			t.Fatal(err)
		}
	case <-releaseCtx.Done():
		t.Fatal("contending lockAuth did not acquire lock after release")
	}
}
