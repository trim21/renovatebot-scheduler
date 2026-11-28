package docker

import (
	"testing"

	"github.com/trim21/renovatebot-scheduler/internal/runner"
)

func TestContainerUser(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{name: "image user by default", cfg: Config{}, want: ""},
		{name: "explicit uid", cfg: Config{UID: 1000}, want: "1000:1000"},
		{name: "explicit uid and gid", cfg: Config{UID: 1000, GID: 2000}, want: "1000:2000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := containerUser(c.cfg); got != c.want {
				t.Fatalf("containerUser() = %q, want %q", got, c.want)
			}
		})
	}
}

func TestContainerConfigRunsAsConfiguredUser(t *testing.T) {
	req := runner.RunRequest{Repo: "trim21/test", RunID: "1"}

	cfg := containerConfig(Config{Image: "renovate:test"}, req)
	if cfg.User != "" {
		t.Fatalf("expected the image user to be kept, got %q", cfg.User)
	}

	cfg = containerConfig(Config{Image: "renovate:test", UID: 1000}, req)
	if cfg.User != "1000:1000" {
		t.Fatalf("expected the container to run as 1000:1000, got %q", cfg.User)
	}
}
