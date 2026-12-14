package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"

	v1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"google.golang.org/protobuf/proto"
)

func cmdResourceManagement(args []string) error {
	if err := rejectSecretConfigurationArgs(append([]string{"resources"}, args...)); err != nil {
		return err
	}
	command := args[0]
	values := map[string]string{}
	var selection []string
	options := true
	for i := 1; i < len(args); i++ {
		key := args[i]
		if key == "--" {
			options = false
			selection = append(selection, key)
			continue
		}
		if options && (key == "--name" || key == "--base-url" || key == "--endpoint" || key == "--auth" || key == "--slug" || key == "--direct-runtime" || key == "--proxy" || key == "--path") {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
				return errors.New("resource option requires a value")
			}
			if _, exists := values[key]; exists {
				return errors.New("duplicate resource option")
			}
			i++
			values[key] = args[i]
		} else {
			selection = append(selection, key)
		}
	}
	flags, positional, err := parseSelectionFlags(selection)
	if err != nil {
		return err
	}
	if flags.target != "" || flags.agent != "" || flags.wait {
		return errors.New("resource management is user+remote scoped; target, agent and wait are unavailable")
	}
	if os.Getenv("AIRLOCK_INTEGRATION_TOKEN") != "" {
		return errors.New("resource management is unavailable with integration credentials")
	}
	if len(positional) != 1 {
		return errors.New("resource management requires exactly one resource address or create type")
	}
	allowed := map[string]bool{}
	switch command {
	case "create":
		for _, key := range []string{"--name", "--base-url", "--endpoint", "--auth"} {
			allowed[key] = true
		}
	case "rename":
		allowed["--name"] = true
		allowed["--slug"] = true
	case "configure":
		allowed["--direct-runtime"] = true
		allowed["--proxy"] = true
	case "test":
		allowed["--path"] = true
	case "delete":
	default:
		return errors.New("unknown resource management command")
	}
	for key := range values {
		if !allowed[key] {
			return errors.New("unsupported option for resource operation")
		}
	}
	if command == "rename" {
		if strings.TrimSpace(values["--name"]) == "" {
			return errors.New("rename requires --name; --slug optionally changes its callable name")
		}
		for _, value := range values {
			if len(value) > 128 || strings.ContainsFunc(value, unicode.IsControl) {
				return errors.New("invalid resource label")
			}
		}
	}
	if command == "configure" {
		if len(values) > 1 {
			return errors.New("--proxy and --direct-runtime cannot be combined")
		}
		for key, value := range values {
			if value != "on" && value != "off" {
				return fmt.Errorf("%s requires on or off", key)
			}
		}
	}
	var address resourceAddress
	if command != "create" {
		address, err = parseResourceAddress(positional[0])
		if err != nil {
			return err
		}
		if address.target != "" {
			return errors.New("resource management requires a global /name or /UUID")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), flags.timeout)
	defer cancel()
	baseURL, token, err := resolveUserRemote(ctx, flags)
	if err != nil {
		return err
	}
	if command == "create" {
		typ := positional[0]
		endpoint := values["--base-url"]
		action := v1.UIAction_UI_ACTION_RESOURCES_CREATE_CONNECTION
		if typ == "mcp_server" {
			action = v1.UIAction_UI_ACTION_RESOURCES_CREATE_MCP_SERVER
			endpoint = values["--endpoint"]
		} else if typ != "connection" {
			return errors.New("resource create supports connection or mcp_server")
		}
		if typ == "connection" && values["--endpoint"] != "" || typ == "mcp_server" && values["--base-url"] != "" {
			return errors.New("endpoint option does not match resource type")
		}
		parsed, e := url.Parse(endpoint)
		if e != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || len(endpoint) > 2048 || strings.ContainsFunc(endpoint, unicode.IsControl) || strings.ContainsFunc(parsed.Path, unicode.IsControl) {
			return errors.New("resource endpoint must be an HTTP(S) URL without credentials, query or fragment")
		}
		name := strings.TrimSpace(values["--name"])
		if name == "" || len(name) > 128 || strings.ContainsFunc(name, unicode.IsControl) {
			return errors.New("resource name is required and must be at most 128 bytes without control characters")
		}
		mode := values["--auth"]
		if mode != "none" && mode != "token" && mode != "oauth" && !(typ == "mcp_server" && mode == "oauth_discovery") {
			return errors.New("explicit supported --auth mode is required")
		}
		if mode != "none" || os.Getenv("AIRLOCK_DEVELOPMENT_SESSION") != "" {
			return emitActionLink(ctx, baseURL, token, &v1.UIActionLinkRequest{Action: action, Parameters: &v1.UIActionLinkRequest_CreateResource{CreateResource: &v1.CreateResourceActionParameters{Url: endpoint, Name: name, Auth: mode}}})
		}
		if typ == "connection" {
			var response v1.CreateConnectionResourceResponse
			if err := mutateResource(ctx, baseURL, token, http.MethodPost, "/api/v1/resources/connections", "create", "", &v1.CreateConnectionResourceRequest{DisplayName: name, BaseUrl: endpoint, AuthMode: "none"}, &response); err != nil {
				return err
			}
			if !deployUUIDRe.MatchString(response.Id) {
				return errors.New("creation was accepted but returned no valid resource identity; inspect inventory without repeating creation")
			}
			if invocationOutput != nil {
				invocationOutput.Operation.ResourceID = response.Id
			}
			return writeProtoJSON(&response)
		}
		var response v1.CreateMCPResourceResponse
		if err := mutateResource(ctx, baseURL, token, http.MethodPost, "/api/v1/resources/mcp-servers", "create", "", &v1.CreateMCPResourceRequest{DisplayName: name, Url: endpoint, AuthMode: "none"}, &response); err != nil {
			return err
		}
		if !deployUUIDRe.MatchString(response.Id) {
			return errors.New("creation was accepted but returned no valid resource identity; inspect inventory without repeating creation")
		}
		if invocationOutput != nil {
			invocationOutput.Operation.ResourceID = response.Id
		}
		return writeProtoJSON(&response)
	}
	resource, err := resolveGlobalResource(ctx, baseURL, token, address.global)
	if err != nil {
		return err
	}
	action := v1.UIAction_UI_ACTION_RESOURCES_CONFIGURE_CONNECTION
	if resource.Type == "mcp_server" {
		action = v1.UIAction_UI_ACTION_RESOURCES_CONFIGURE_MCP_SERVER
	} else if resource.Type != "connection" && command == "configure" {
		return errors.New("resource configure supports connection or mcp_server")
	}
	path := "/api/v1/resources/" + url.PathEscape(resource.Type) + "/" + resource.Id
	if command == "test" {
		if resource.Type == "connection" {
			if values["--path"] == "" {
				return errors.New("connection test requires explicit --path; use resources status for metadata-only diagnostics")
			}
			var response v1.InvokeConnectionResponse
			if err := doProto(ctx, baseURL, http.MethodPost, "/api/v1/resources/connections/"+resource.Id+"/request", token, &v1.InvokeConnectionRequest{Method: "GET", Path: values["--path"]}, &response); err != nil {
				return err
			}
			if response.StatusCode >= 400 {
				return errors.New("resource test returned an HTTP error")
			}
			return writeProtoJSON(&response)
		}
		if resource.Type != "mcp_server" || values["--path"] != "" {
			return errors.New("test supports connection with --path or MCP tool discovery")
		}
		var response v1.ListIntegrationMCPToolsResponse
		if err := doProto(ctx, baseURL, http.MethodGet, "/api/v1/resources/mcp_servers/"+resource.Id+"/tools", token, nil, &response); err != nil {
			return err
		}
		return writeProtoJSON(&response)
	}
	if command == "configure" && len(values) == 0 {
		return emitActionLink(ctx, baseURL, token, resourceAction(action, resource.Id))
	}
	if os.Getenv("AIRLOCK_DEVELOPMENT_SESSION") != "" {
		return emitActionLink(ctx, baseURL, token, &v1.UIActionLinkRequest{Action: v1.UIAction_UI_ACTION_RESOURCES_OPEN, Parameters: &v1.UIActionLinkRequest_Resource{Resource: &v1.ResourceActionParameters{Id: resource.Id, Type: resource.Type}}})
	}
	switch command {
	case "rename":
		if err := mutateResource(ctx, baseURL, token, http.MethodPatch, path, command, resource.Id, &v1.RenameResourceRequest{DisplayName: values["--name"], Slug: values["--slug"]}, nil); err != nil {
			return err
		}
	case "configure":
		if proxy, ok := values["--proxy"]; ok {
			err = mutateResource(ctx, baseURL, token, http.MethodPut, path+"/proxy", command, resource.Id, &v1.SetResourceProxyRequest{UseProxy: proto.Bool(proxy == "on")}, nil)
		} else {
			err = mutateResource(ctx, baseURL, token, http.MethodPut, path+"/runtime", command, resource.Id, &v1.SetResourceDirectRuntimeRequest{AllowDirectRuntime: values["--direct-runtime"] == "on"}, nil)
		}
		if err != nil {
			return err
		}
	case "delete":
		if err := mutateResource(ctx, baseURL, token, http.MethodDelete, path, command, resource.Id, nil, nil); err != nil {
			return err
		}
	}
	return writeJSONData(map[string]any{"resourceId": resource.Id, "operation": command, "completed": true})
}

func mutateResource(ctx context.Context, baseURL, token, method, path, command, id string, input, output proto.Message) error {
	if invocationOutput != nil {
		invocationOutput.Operation = &cliOperation{Kind: "resource_configuration", Action: command, ResourceID: id, Admission: "unknown"}
	}
	if err := doProto(ctx, baseURL, method, path, token, input, output); err != nil {
		const unavailable = "resource proxy is unavailable on this server"
		var status *httpStatusError
		if _, proxy := input.(*v1.SetResourceProxyRequest); proxy && errors.As(err, &status) && status.StatusCode == http.StatusConflict && (status.Message == unavailable || status.Detail == unavailable) {
			if invocationOutput != nil {
				invocationOutput.Operation.Admission = "rejected"
			}
			return errors.New("resource change rejected: " + unavailable)
		}
		return fmt.Errorf("resource change was not confirmed; inspect inventory before retrying: %w", admissionFailure(err))
	}
	if invocationOutput != nil {
		invocationOutput.Operation.Admission = "accepted"
	}
	return nil
}
