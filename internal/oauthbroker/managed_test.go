package oauthbroker

import "testing"

func TestCheckManagedClient(t *testing.T) {
	for _, tc := range []struct {
		name, id, callback string
		wantOK             bool
	}{
		{"disabled", "", "", true},
		{"exact HTTPS", "myllra-chatgpt", "https://chatgpt.com/connector/oauth/staging", true},
		{"missing callback", "myllra-chatgpt", "", false},
		{"missing ID", "", "https://chatgpt.com/connector/oauth/staging", false},
		{"HTTP loopback", "myllra-chatgpt", "http://localhost:8787/callback", false},
		{"whitespace", " myllra-chatgpt", "https://chatgpt.com/callback", false},
		{"credentials", "myllra-chatgpt", "https://u:p@chatgpt.com/callback", false},
		{"fragment", "myllra-chatgpt", "https://chatgpt.com/callback#verify", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckManagedClient(tc.id, tc.callback)
			if (err == nil) != tc.wantOK {
				t.Fatalf("got %v, wantOK %v", err, tc.wantOK)
			}
		})
	}
}
