package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/google/uuid"
)

func sourceRecoveryPending(root string) (bool, error) {
	for _, name := range []string{"journal.json", "executable.json"} {
		if _, err := os.Lstat(filepath.Join(root, ".airlock", "local", "source-sync", name)); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func recoverSource(args []string) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		usage(os.Stdout)
		return nil
	}
	root := "."
	var forwarded []string
	status, directorySet := false, false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--status":
			status = true
		case "--resolve", "--restart", "--json":
			forwarded = append(forwarded, args[i])
		case "--timeout":
			if i+1 >= len(args) {
				return errors.New("recover --timeout requires a duration")
			}
			i++
			forwarded = append(forwarded, "--timeout", args[i])
		default:
			if directorySet || strings.HasPrefix(args[i], "-") {
				return fmt.Errorf("unsupported recover argument %q", args[i])
			}
			root, directorySet = args[i], true
		}
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if pending, err := sourceRecoveryPending(absolute); err != nil {
		return err
	} else if !pending {
		info, areaErr := os.Lstat(filepath.Join(absolute, ".airlock/local/source-sync"))
		if !status || areaErr != nil || !info.IsDir() {
			return errors.New("no pending source recovery in this exact directory; no enclosing repository was selected")
		}
	}
	sync, err := sourcebundle.OpenSourceSync(absolute)
	if err != nil {
		return err
	}
	if status {
		var bytes int64
		walkErr := filepath.WalkDir(sync.Area, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			bytes += info.Size()
			return nil
		})
		if walkErr != nil {
			sync.Close()
			return walkErr
		}
		fmt.Printf("Source recovery: operation=%q state=%q\nData: %q\nRecovery file bytes: %d (executable, snapshots, backups and any retired user data).\nAt most one retained executable; unresolved originals and retired receipts do not auto-expire. No source was changed.\n", sync.Journal.ID, sync.Journal.State, sync.Area, bytes)
		return sync.Close()
	}
	if sync.Journal.ID == "" {
		err := sync.CleanupUnstartedExecutable()
		return errors.Join(err, sync.Close())
	}
	id := sync.Journal.ID
	if _, err := uuid.Parse(id); err != nil || !json.Valid(sync.Journal.Request) {
		sync.Close()
		return errors.New("invalid retained source journal identity; recovery refused without changing source")
	}
	// This phase already verified and removed all data staging. Finalize only
	// the bound executable/journal, including after a Windows recovery child exit.
	if sync.Journal.State == "executable_cleanup" {
		err := sync.Cleanup()
		return errors.Join(err, sync.Close())
	}
	descriptor, err := sync.ValidateRecoveryExecutable()
	if err != nil {
		sync.Close()
		return err
	}
	executable := sync.RecoveryExecutablePath()
	if err := sync.Close(); err != nil {
		return err
	}
	childErr := execute(absolute, executable, append([]string{"_recover-source", absolute, id, descriptor.SHA256}, forwarded...)...)
	// The child reacquires the normal source lock and verifies its running image
	// before touching files. Reacquire after exit, never overlap source writers.
	if pending, err := sourceRecoveryPending(absolute); err != nil {
		return errors.Join(childErr, err)
	} else if !pending {
		return childErr
	}
	sync, err = sourcebundle.OpenSourceSync(absolute)
	if err != nil {
		return errors.Join(childErr, err)
	}
	defer sync.Close()
	if sync.Journal.ID == id && sync.Journal.ExecutableSHA256 == descriptor.SHA256 && sync.Journal.State == "executable_cleanup" {
		return errors.Join(childErr, sync.Cleanup())
	}
	return childErr
}
