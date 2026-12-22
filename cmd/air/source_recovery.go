package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/airlockrun/agentsdk/sourcebundle"
)

// cmdSourceRecovery is invoked only by explicit launcher dispatch. It never
// selects a tool version or parses go.mod; the retained receipt supplies target
// coordinates and the normal source synchronization lock protects application.
func cmdSourceRecovery(args []string) error {
	if len(args) < 3 {
		return errors.New("source recovery requires workspace, operation and executable identities")
	}
	root, id, digest := args[0], args[1], args[2]
	sync, err := sourcebundle.OpenSourceSync(root)
	if err != nil {
		return err
	}
	defer sync.Close()
	if err := sync.VerifyRunningRecovery(id, digest); err != nil {
		return err
	}
	if sync.Journal.Pull {
		switch {
		case len(args) == 3:
			err = sync.FinishPull()
		case len(args) == 4 && args[3] == "--restart":
			err = sync.RetirePull()
			if err == nil {
				fmt.Println("Unapplied pull retained. Run a separate pull when ready.")
			}
		default:
			return errors.New("ordinary pull recovery accepts only an explicit pre-apply --restart or no options")
		}
		if errors.Is(err, sourcebundle.ErrRecoveryExecutableBusy) {
			if sync.Journal.ID == "" {
				return errors.New("unapplied pull retained; run airlock recover again to remove the verified executable after this process exits")
			}
			fmt.Println("Pull recovered. The launcher will remove the verified executable after this process exits.")
			return nil
		}
		return err
	}
	if sync.Journal.State == "complete" || sync.Journal.State == "cleaning" || sync.Journal.State == "executable_cleanup" {
		err := sync.Cleanup()
		if errors.Is(err, sourcebundle.ErrRecoveryExecutableBusy) {
			fmt.Println("Source and metadata recovered. The launcher will remove the verified executable after this process exits.")
			return nil
		}
		return err
	}
	var saved sourceSyncRequest
	if json.Unmarshal(sync.Journal.Request, &saved) != nil || saved.AppID == "" || saved.Target == "" || saved.RemoteName == "" || saved.Path != "/api/v1/agents/"+saved.AppID+"/deployments/"+saved.Target+"/source/reconciliations/"+id {
		return errors.New("retained source request has invalid origin/target coordinates")
	}
	options := []string{root, "--merge", "--url", saved.Origin, "--agent", saved.AppID, "--remote", saved.RemoteName, "--target", saved.Target}
	for i := 3; i < len(args); i++ {
		switch args[i] {
		case "--resolve", "--restart":
			options = append(options, args[i])
		case "--timeout":
			if i+1 >= len(args) {
				return errors.New("recovery --timeout needs a duration")
			}
			i++
			options = append(options, "--timeout", args[i])
		default:
			return fmt.Errorf("unsupported source recovery option %q", strings.TrimSpace(args[i]))
		}
	}
	flags, _, err := parseSourceFlags(options, true)
	if err != nil {
		return err
	}
	// Keep the verified lock through target resolution, retirement and apply.
	// No successor journal can replace the dispatched operation in between.
	err = cmdPullMergeLocked(context.WithValue(context.Background(), retainedRecoveryContextKey{}, true), root, flags, sync)
	if errors.Is(err, sourcebundle.ErrRecoveryExecutableBusy) {
		fmt.Println("Source and metadata recovered. The launcher will remove the verified executable after this process exits.")
		if errors.Is(err, errSourceTargetAdvanced) {
			return errSourceTargetAdvanced
		}
		return nil
	}
	return err
}
