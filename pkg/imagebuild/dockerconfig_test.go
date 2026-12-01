package imagebuild

import (
	"encoding/json"
	"testing"
)

func TestMergeDockerConfigJSON(t *testing.T) {
	t.Run("no pull configs returns push config unchanged", func(t *testing.T) {
		push := []byte(`{"auths":{"harbor.example.com":{"auth":"cHVzaA=="}}}`)
		got, err := MergeDockerConfigJSON(push)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(got) != string(push) {
			t.Fatalf("got %s, want %s", got, push)
		}
	})

	t.Run("merges pull configs and push takes precedence on collision", func(t *testing.T) {
		push := []byte(`{"auths":{"harbor.example.com":{"auth":"cHVzaA=="}},"credHelpers":{"gcr.io":"gcr"}}`)
		pull1 := []byte(`{"auths":{"ghcr.io":{"auth":"cHVsbDE="},"harbor.example.com":{"auth":"b2xk"}}}`)
		pull2 := []byte(`{"auths":{"nvcr.io":{"auth":"cHVsbDI="}}}`)

		got, err := MergeDockerConfigJSON(push, pull1, pull2)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var parsed struct {
			Auths       map[string]map[string]string `json:"auths"`
			CredHelpers map[string]string            `json:"credHelpers"`
		}
		if err := json.Unmarshal(got, &parsed); err != nil {
			t.Fatalf("unmarshal merged config: %v", err)
		}
		if parsed.Auths["harbor.example.com"]["auth"] != "cHVzaA==" {
			t.Fatalf("expected push auth to win, got %q", parsed.Auths["harbor.example.com"]["auth"])
		}
		if parsed.Auths["ghcr.io"]["auth"] != "cHVsbDE=" {
			t.Fatalf("expected ghcr.io pull auth, got %q", parsed.Auths["ghcr.io"]["auth"])
		}
		if parsed.Auths["nvcr.io"]["auth"] != "cHVsbDI=" {
			t.Fatalf("expected nvcr.io pull auth, got %q", parsed.Auths["nvcr.io"]["auth"])
		}
		if parsed.CredHelpers["gcr.io"] != "gcr" {
			t.Fatalf("expected credHelpers preserved, got %v", parsed.CredHelpers)
		}
	})

	t.Run("invalid pull json returns error", func(t *testing.T) {
		push := []byte(`{"auths":{}}`)
		if _, err := MergeDockerConfigJSON(push, []byte(`not-json`)); err == nil {
			t.Fatal("expected error for invalid pull json")
		}
	})
}
