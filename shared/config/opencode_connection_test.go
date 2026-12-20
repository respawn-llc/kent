package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenCodeConnectionReadsAndEditsServerEnvironmentReference(t *testing.T) {
	for _, protocol := range []ConnectionProtocol{"opencode-go", "opencode-console"} {
		t.Run(string(protocol), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "config.toml")
			const start = "connection = \"team\"\n[connections.team]\n"
			for _, invalid := range []string{
				"",
				"environment_variable = \" \"\n",
				"environment_variable = \"OLD_KEY\"\nendpoint = \"https://override.example/v1\"\n",
			} {
				if err := os.WriteFile(path, []byte(start+"protocol = \""+string(protocol)+"\"\n"+invalid), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := LoadGlobal(LoadOptions{ConfigRoot: root}); err == nil {
					t.Errorf("configuration accepted invalid connection fields: %q", invalid)
				}
			}
			if err := os.WriteFile(path, []byte(start+"protocol = \""+string(protocol)+"\"\nenvironment_variable = \"OLD_KEY\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			app, err := LoadGlobal(LoadOptions{ConfigRoot: root})
			if err != nil {
				t.Fatalf("load configured %s: %v", protocol, err)
			}
			if conn := app.Settings.Connections["team"]; conn.Protocol != protocol || conn.Endpoint != nil || conn.EnvironmentVariable == nil || *conn.EnvironmentVariable != "OLD_KEY" {
				t.Fatalf("configured connection = %+v", conn)
			}
			if err := SetProviderConnectionEnvironment(path, "team", "NEW_KEY"); err != nil {
				t.Fatal(err)
			}
			app, err = LoadGlobal(LoadOptions{ConfigRoot: root})
			if err != nil {
				t.Fatal(err)
			}
			if conn := app.Settings.Connections["team"]; conn.Protocol != protocol || conn.Endpoint != nil || conn.EnvironmentVariable == nil || *conn.EnvironmentVariable != "NEW_KEY" {
				t.Fatalf("edited connection = %+v", conn)
			}
		})
	}
}
