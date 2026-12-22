package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTransportDefaultsAndValidation(t *testing.T) {
	dir := t.TempDir()
	for _, test := range []struct {
		name, transport string
		valid           bool
	}{
		{"default", "", true}, {"auto", "auto", true}, {"quic", "quic", true},
		{"udpfec", "udpfec", true}, {"legacy-fec", "fec", false}, {"unknown", "tcp", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(dir, test.name+".yaml")
			text := "server: \"127.0.0.1:4433\"\npsk: \"test-only\"\n"
			if test.transport != "" {
				text += "transport: " + test.transport + "\n"
			}
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadClient(path)
			if (err == nil) != test.valid {
				t.Fatalf("valid=%v err=%v", test.valid, err)
			}
			if test.valid && cfg.Transport == "" {
				t.Fatal("empty effective transport")
			}
			if test.name == "default" && cfg.Transport != "quic" {
				t.Fatalf("legacy default changed: %s", cfg.Transport)
			}
		})
	}
}
