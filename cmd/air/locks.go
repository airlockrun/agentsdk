package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/google/uuid"
)

func cmdLocks(args []string) error {
	if len(args) == 0 {
		return errors.New("locks requires list, recover <lock-id>, or developer <lock-id>")
	}
	if os.Getenv("AIRLOCK_INTEGRATION_TOKEN") != "" {
		return errors.New("locks requires operator authentication, not a codegen integration token")
	}
	command := args[0]
	flags := integrationTargetFlags{}
	var positional []string
	for i := 1; i < len(args); i++ {
		handled, err := consumeIntegrationTargetFlag(args, &i, &flags)
		if err != nil {
			return err
		}
		if handled {
			continue
		}
		if strings.HasPrefix(args[i], "--") {
			return fmt.Errorf("unknown locks flag %q", args[i])
		}
		positional = append(positional, args[i])
	}
	if command != "list" && command != "recover" && command != "developer" {
		return fmt.Errorf("unknown locks subcommand %q", command)
	}
	lockID := uuid.Nil
	if command == "list" {
		if len(positional) != 0 {
			return errors.New("locks list takes no arguments")
		}
	} else {
		if len(positional) != 1 {
			return errors.New("locks operation requires one exact lock UUID")
		}
		var err error
		lockID, err = uuid.Parse(positional[0])
		if err != nil || lockID == uuid.Nil {
			return errors.New("invalid lock UUID")
		}
	}
	ctx := context.Background()
	target, err := resolveDeployment(ctx, targetFlags{dir: ".", url: flags.url, remote: flags.remote, agent: flags.agent, target: flags.target}, false)
	if err != nil {
		return err
	}
	setSelectedContext(target)
	var inspection airlockv1.ListDeploymentLocksResponse
	if err := doProto(ctx, target.baseURL, http.MethodGet, target.path("/locks"), target.token, nil, &inspection); err != nil {
		return err
	}
	if command == "list" {
		return writeProtoData(&inspection)
	}
	found := false
	for _, lock := range inspection.Locks {
		found = found || lock.Id == lockID.String()
	}
	if !found {
		return errors.New("selected lock is not active on this deployment")
	}
	if command == "recover" && !inspection.CanRecover || command == "developer" && !inspection.CanSendToDeveloper {
		return errors.New("current operator is not authorized for this lock operation")
	}
	requestID := uuid.NewString()
	if invocationOutput != nil {
		invocationOutput.Operation = &cliOperation{Kind: "deployment_lock", Admission: "unknown", Action: command, RuntimeID: target.info.Id, LockID: lockID.String(), RequestID: requestID}
	}
	if command == "recover" {
		var result airlockv1.TaskResponse
		if err := doProto(ctx, target.baseURL, http.MethodPost, target.path("/locks/recover"), target.token, &airlockv1.RecoverDeploymentLockRequest{LockId: lockID.String()}, &result); err != nil {
			return fmt.Errorf("lock recovery acceptance is unconfirmed; inspect tasks without replaying: %w", admissionFailure(err))
		}
		if invocationOutput != nil {
			invocationOutput.Operation.Admission = "accepted"
			invocationOutput.Operation.TaskID = result.Id
		}
		return writeProtoData(&result)
	}
	var result airlockv1.CreateDeveloperSessionResponse
	if err := doProto(ctx, target.baseURL, http.MethodPost, target.path("/locks/developer"), target.token, &airlockv1.SendLockToDeveloperRequest{LockId: lockID.String(), RequestId: requestID}, &result); err != nil {
		return fmt.Errorf("developer admission is unconfirmed (request %s); inspect conversations without replaying: %w", requestID, admissionFailure(err))
	}
	if invocationOutput != nil {
		invocationOutput.Operation.Admission = "accepted"
	}
	return writeProtoData(&result)
}
