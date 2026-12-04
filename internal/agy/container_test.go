package agy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostLoginSnapshotExcludesRenewableCredentials(t *testing.T) {
	source := filepath.Join(t.TempDir(), "login")
	original := []byte(`{"auth_method":"gcp","project_id":"project","user_tier":"standard-tier",
		"private":"host-only","token":{"access_token":"short-lived","expiry":"2099-03-04T12:00:00Z",
		"token_type":"Bearer","refresh_token":"host-only","future_credential":"host-only"}}`)
	if err := os.WriteFile(source, original, 0600); err != nil {
		t.Fatal(err)
	}
	path, err := snapshotLogin(source)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal("login snapshot is not private")
	}
	data, err := os.ReadFile(path)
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
	if data, err := os.ReadFile(source); err != nil || !bytes.Equal(data, original) {
		t.Fatal("snapshot creation changed the host login")
	}
}

func TestUnusableHostLoginFailsWithoutLeakingCredentials(t *testing.T) {
	for _, expiry := range []string{"private-value", "2020-01-01T00:00:00Z"} {
		source := filepath.Join(t.TempDir(), "login")
		data := `{"auth_method":"consumer","token":{"access_token":"private-value","expiry":"` + expiry + `"}}`
		if err := os.WriteFile(source, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := snapshotLogin(source); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatal("bad host login accepted or credential included in error")
		}
	}
}
