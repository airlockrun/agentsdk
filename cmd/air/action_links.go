package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	v1 "github.com/airlockrun/agentsdk/internal/airlockv1"
)

func emitActionLink(ctx context.Context, baseURL, token string, request *v1.UIActionLinkRequest) error {
	var response v1.UIActionLinkResponse
	if err := doProto(ctx, baseURL, http.MethodPost, "/api/v1/ui/action-links", token, request, &response); err != nil {
		return err
	}
	link, err := url.Parse(response.Url)
	if err != nil || link.Host == "" || link.User != nil || (link.Scheme != "https" && link.Scheme != "http") || !strings.Contains(link.Path, "/actions/v1/") {
		return errors.New("server returned an invalid UI action link")
	}
	fmt.Printf("Human action required: %s\n", safeTableCell(response.Url))
	setResult(map[string]any{"requiresHumanAction": true, "actionUrl": response.Url}, "completed")
	return nil
}

func resourceAction(action v1.UIAction, id string) *v1.UIActionLinkRequest {
	return &v1.UIActionLinkRequest{Action: action, Parameters: &v1.UIActionLinkRequest_Resource{Resource: &v1.ResourceActionParameters{Id: id}}}
}

func rejectSecretConfigurationArgs(args []string) error {
	if len(args) < 2 || (args[0] != "resources" && args[0] != "env") {
		return nil
	}
	if args[0] == "resources" && args[1] != "create" && args[1] != "configure" && args[1] != "rename" && args[1] != "delete" {
		return nil
	}
	expectValue := false
	for _, arg := range args[2:] {
		if arg == "--" {
			if expectValue {
				return errors.New("configuration option requires a value before the payload separator")
			}
			break
		}
		value := expectValue
		expectValue = false
		key, _, inline := strings.Cut(arg, "=")
		if strings.HasPrefix(key, "--") && key != "--" {
			if _, known := optionDefinitions[key]; !known {
				return errors.New("unsupported configuration option; credentials must be entered in the authenticated UI")
			}
		}
		switch key {
		case "--token", "--api-key", "--apiKey", "--client-secret", "--password", "--secret", "--input", "--json-file", "--file", "--stdin", "--credentials", "--headers":
			return errors.New("resource and environment configuration does not accept secret or raw payload input; use authenticated UI configuration")
		}
		if definition, known := optionDefinitions[key]; !value && known && definition.Value != "" && !inline {
			expectValue = true
		}
	}
	return nil
}
