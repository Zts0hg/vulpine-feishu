package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPublishedConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "channel.json")
	data, err := os.ReadFile("channel.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	b, err := openBridge(message{Kind: "init", Config: path, Projects: []string{"client", "server"}, Version: 1, Package: "feishu"}, "app")
	if err != nil || b.cfg.Groups["oc_client"] != "client" || len(b.eligible("ou_wang")) != 2 || len(b.eligible("ou_li")) != 1 {
		t.Fatalf("invalid example %v", err)
	}
}
