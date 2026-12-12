package harbor

import (
	"fmt"
	"strings"
	"testing"
)

func TestHarborConfigRedactsPassword(t *testing.T) {
	const secret = "harbor-password-leak"
	cfg := Config{
		URL:      "https://harbor.example.com",
		Username: "admin",
		Password: secret,
	}
	for _, v := range []any{cfg, &cfg} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			out := fmt.Sprintf(verb, v)
			if strings.Contains(out, secret) {
				t.Fatalf("harbor.Config formatted with %q leaked the password: %s", verb, out)
			}
			if !strings.Contains(out, "[REDACTED]") {
				t.Fatalf("harbor.Config formatted with %q lacks [REDACTED]: %s", verb, out)
			}
		}
	}

	robot := RobotAccount{ID: 1, Name: "robot$team", Secret: secret}
	for _, verb := range []string{"%v", "%#v"} {
		out := fmt.Sprintf(verb, robot)
		if strings.Contains(out, secret) {
			t.Fatalf("harbor.RobotAccount formatted with %q leaked the secret: %s", verb, out)
		}
	}
}
