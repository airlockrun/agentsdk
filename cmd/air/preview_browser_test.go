package main

import "testing"

func TestPreviewBrowserDestination(t *testing.T) {
	const origin = "https://preview.example"
	const path = "/__air/preview?code=secret"
	if _, err := validatePreviewURL(origin+path, origin); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"https://production.example" + path, origin + path + "&code=other", origin + "/app?code=secret", origin + path + "#other"} {
		if _, err := validatePreviewURL(link, origin); err == nil {
			t.Fatal("accepted mismatched handoff")
		}
	}
}
