package registry

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const testSecret = "registry-secret-value-42"

func assertRedacted(t *testing.T, label string, v any) {
	t.Helper()
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		out := fmt.Sprintf(verb, v)
		if strings.Contains(out, testSecret) {
			t.Fatalf("%s formatted with %q leaked the secret: %s", label, verb, out)
		}
		if !strings.Contains(out, RedactedValue) {
			t.Fatalf("%s formatted with %q lacks %s: %s", label, verb, RedactedValue, out)
		}
	}
}

func TestRegistryConfigRedactsPassword(t *testing.T) {
	cfg := Config{
		URL:                 "https://harbor.example.com",
		Username:            "robot$imgbuild",
		Password:            testSecret,
		PublicProject:       "public",
		RobotTTL:            time.Hour,
		RotationGracePeriod: time.Minute,
		RotationThreshold:   0.2,
	}
	assertRedacted(t, "registry.Config", cfg)
	assertRedacted(t, "registry.Config pointer", &cfg)

	out := cfg.String()
	if !strings.Contains(out, "harbor.example.com") || !strings.Contains(out, "robot$imgbuild") {
		t.Fatalf("non-secret fields were stripped: %s", out)
	}

	empty := Config{URL: cfg.URL}
	if out := empty.String(); strings.Contains(out, RedactedValue) {
		t.Fatalf("empty password must not be marked redacted: %s", out)
	}
}

func TestRobotAccountRedactsSecret(t *testing.T) {
	robot := RobotAccount{
		ID:        42,
		Name:      "robot$team-a",
		Secret:    testSecret,
		ExpiresAt: time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
	}
	assertRedacted(t, "registry.RobotAccount", robot)
	assertRedacted(t, "registry.RobotAccount pointer", &robot)
	assertRedacted(t, "registry.Robot", robot)
}
