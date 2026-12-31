package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func previewActor(actor string) error {
	switch actor {
	case "anonymous", "alice", "bob":
		return nil
	}
	return errors.New("--as requires anonymous, alice, or bob")
}

func previewBrowser(command string, args []string) error {
	actor := "developer"
	var flags []string
	for i := 0; i < len(args); i++ {
		if args[i] != "--as" {
			flags = append(flags, args[i])
			continue
		}
		if actor != "developer" || i+1 == len(args) {
			return errors.New("supply --as once with a preview actor")
		}
		i++
		actor = args[i]
		if err := previewActor(actor); err != nil {
			return err
		}
	}
	f, pos, err := parseTargetFlags(flags)
	if err != nil {
		return err
	}
	if len(pos) > 0 || f.target != "" || f.wait {
		return errors.New("preview browser commands use the saved preview without --target or --wait")
	}
	f.target = "preview"
	ctx, cancel := context.WithTimeout(context.Background(), f.timeout)
	defer cancel()
	s, err := resolveDeployment(ctx, f, false)
	if err != nil {
		return err
	}
	if s.info.Kind != "personal_preview" {
		return errors.New("a personal preview is required")
	}
	setSelectedContext(s)
	response, err := doAuthenticatedHTTP(ctx, s.baseURL, s.token, func(token string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+s.path("/preview-link/"+actor), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return req, nil
	})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		return fmt.Errorf("preview handoff failed: HTTP %d", response.StatusCode)
	}
	expected := s.info.RouteBaseUrl
	if actor != "developer" {
		expected = s.info.AnonymousViewUrl
	}
	link, err := validatePreviewURL(response.Header.Get("Location"), expected)
	if err != nil {
		return err
	}
	if command == "open" {
		if err := openURL(link); err != nil {
			return errors.New("could not open preview browser; use preview signedurl to request a new link")
		}
		setResult(map[string]string{"actor": actor}, "opened")
		return nil
	}
	setResult(map[string]string{"url": link, "actor": actor}, "created")
	if !f.json {
		fmt.Println(link)
	}
	return nil
}

func validatePreviewURL(raw, expected string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" || u.Scheme+"://"+u.Host != strings.TrimSuffix(expected, "/") || u.EscapedPath() != "/__air/preview" || u.Query().Get("code") == "" || len(u.Query()["code"]) != 1 || len(u.Query()) != 1 {
		return "", errors.New("invalid preview handoff destination")
	}
	return raw, nil
}
