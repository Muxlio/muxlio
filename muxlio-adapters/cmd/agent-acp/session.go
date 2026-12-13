package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// ACP v1 has no canonical server version field. Pin the launched executable
// bytes and argument vector instead. The attempt working directory is
// deliberately excluded: each attempt executes in its own workspace snapshot,
// so including it would make every resumed turn look like a different runner
// and permanently break durable sessions.
func acpRunnerIdentity(program string, args []string, _ string) (string, string, error) {
	path, err := exec.LookPath(program)
	if err != nil {
		return "", "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	binary, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer binary.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, binary); err != nil {
		return "", "", err
	}
	config, err := json.Marshal(append([]string{path}, args...))
	if err != nil {
		return "", "", fmt.Errorf("encode ACP runner configuration: %w", err)
	}
	h := sha256.New()
	_, _ = h.Write(hash.Sum(nil))
	_, _ = h.Write(config)
	return path, "acp-v1-sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
