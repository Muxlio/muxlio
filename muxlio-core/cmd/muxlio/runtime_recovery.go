package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

const recoveryPending = "recovery.pending"

func checkRuntimeActivation(root string) error {
	if root == "" {
		root = defaultRuntime()
	}
	_, err := os.Lstat(filepath.Join(root, recoveryPending))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("restored runtime is inactive; fence the original and reconcile external effects and deliveries before running muxlio runtime activate")
}

func checkServiceRuntimeActivation(config serviceConfig) error {
	// A restored config stays gated even when an environment override points
	// at a different runtime. In particular it must not restart the source.
	if err := checkRuntimeActivation(filepath.Dir(config.configPath)); err != nil {
		return err
	}
	return checkRuntimeActivation(config.RuntimeDir)
}

func cmdRuntimeActivate(args []string, globalDataDir string) int {
	flags := flag.NewFlagSet("runtime activate", flag.ContinueOnError)
	root := flags.String("data-dir", globalDataDir, "restored runtime directory")
	confirm := flags.Bool("confirm-recovery", false, "confirm the original is fenced and unresolved operations and deliveries have been reconciled")
	if err := flags.Parse(reorderArgs(args)); err != nil {
		return 2
	}
	if *root == "" || !*confirm || flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: muxlio runtime activate --data-dir <restored-dir> --confirm-recovery")
		return 2
	}
	if err := activateRuntime(*root); err != nil {
		fmt.Fprintln(os.Stderr, "error activating restored runtime:", err)
		return 1
	}
	fmt.Println("Restored runtime activated. Start it explicitly when ready.")
	return 0
}

func activateRuntime(root string) error {
	marker := filepath.Join(root, recoveryPending)
	if _, err := os.Lstat(marker); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(root, "service.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := tryLockFile(lock, fileLockExclusive); err != nil {
		if lockErrorUnsupported(err) {
			return err
		}
		return fmt.Errorf("restored runtime is locked: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "backup-manifest.json"))
	if err != nil {
		return err
	}
	var manifest backupManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	if !filepath.IsAbs(manifest.SourceRuntime) {
		return fmt.Errorf("manifest has no absolute source runtime")
	}
	// openNonblockNoFollow is 0 without unix flags, so opening the source
	// lock could block on a FIFO there; fail explicit instead. (The first
	// lock above already errors on such platforms, this guards the open.)
	if !lockingSupported {
		return errFileLockingUnsupported
	}
	sourceLock, err := os.OpenFile(filepath.Join(manifest.SourceRuntime, "service.lock"), os.O_RDONLY|openNonblockNoFollow, 0)
	if err == nil {
		defer sourceLock.Close()
		if err := tryLockFile(sourceLock, fileLockExclusive); err != nil {
			if lockErrorUnsupported(err) {
				return err
			}
			return fmt.Errorf("original runtime is locked; fence it before activating")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Remove(marker)
}
