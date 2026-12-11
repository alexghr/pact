package claude

import "testing"

func TestMatchSubscriptionRefresh(t *testing.T) {
	for _, tc := range []struct {
		contentType, body string
		matches           bool
	}{
		{"application/json; charset=utf-8", `{"grant_type":"refresh_token","refresh_token":"dummy","client_id":"cli"}`, true},
		{"application/json", `{"grant_type":"refresh_token","refresh_token":"other"}`, false},
		{"application/json", `{"grant_type":"authorization_code","refresh_token":"dummy"}`, false},
		{"application/x-www-form-urlencoded", `grant_type=refresh_token&refresh_token=dummy`, false},
	} {
		if matchesRefresh("dummy", tc.contentType, []byte(tc.body)) != tc.matches {
			t.Errorf("unexpected interception decision for %s: %s", tc.contentType, tc.body)
		}
	}
}
