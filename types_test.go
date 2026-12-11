package agentsdk

import (
	"mime"
	"testing"
)

func TestAuthRequiredError(t *testing.T) {
	err := &AuthRequiredError{
		Slug:     "gmail",
		ConnName: "Gmail",
		AuthURL:  "https://airlock.test/auth/gmail",
	}

	ae, ok := IsAuthRequired(err)
	if !ok {
		t.Fatal("expected IsAuthRequired to return true")
	}
	if ae.Slug != "gmail" {
		t.Fatalf("expected gmail, got %s", ae.Slug)
	}
}

func TestResolveDisplayPart(t *testing.T) {
	// Minimal PNG header (8 bytes).
	pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}

	tests := []struct {
		name             string
		input            DisplayPart
		wantType         DisplayPartType
		wantMime         string
		wantFile         string
		registryFilename bool
	}{
		{
			name:     "png bytes infers image/png",
			input:    DisplayPart{Data: pngHeader},
			wantType: DisplayPartTypeImage,
			wantMime: "image/png",
			wantFile: "image.png",
		},
		{
			name:     "unknown bytes default to octet-stream file",
			input:    DisplayPart{Data: []byte{0x00, 0x01, 0x02}},
			wantType: DisplayPartTypeFile,
			wantMime: "application/octet-stream",
			wantFile: "file.bin",
		},
		{
			name:             "explicit mimeType infers type",
			input:            DisplayPart{MimeType: "audio/mpeg"},
			wantType:         DisplayPartTypeAudio,
			wantMime:         "audio/mpeg",
			registryFilename: true,
		},
		{
			name:             "explicit mimeType video",
			input:            DisplayPart{MimeType: "video/mp4"},
			wantType:         DisplayPartTypeVideo,
			wantMime:         "video/mp4",
			registryFilename: true,
		},
		{
			name:     "explicit audio filename is independent of the MIME registry",
			input:    DisplayPart{MimeType: "audio/mpeg", Filename: "recording.mp3"},
			wantType: DisplayPartTypeAudio,
			wantMime: "audio/mpeg",
			wantFile: "recording.mp3",
		},
		{
			name:     "source video filename is independent of the MIME registry",
			input:    DisplayPart{MimeType: "video/mp4", Source: "clips/recording.mp4"},
			wantType: DisplayPartTypeVideo,
			wantMime: "video/mp4",
			wantFile: "recording.mp4",
		},
		{
			name:     "text-only part gets type text",
			input:    DisplayPart{Text: "hello"},
			wantType: DisplayPartTypeText,
			wantMime: "",
			wantFile: "",
		},
		{
			name:     "explicit type and filename unchanged",
			input:    DisplayPart{Type: DisplayPartTypeFile, Filename: "report.pdf", MimeType: "application/pdf"},
			wantType: DisplayPartTypeFile,
			wantMime: "application/pdf",
			wantFile: "report.pdf",
		},
		{
			name:     "source-based part preserves the original filename",
			input:    DisplayPart{Type: DisplayPartTypeImage, Source: "charts/rev.png", MimeType: "image/png"},
			wantType: DisplayPartTypeImage,
			wantMime: "image/png",
			wantFile: "rev.png",
		},
		{
			name:     "url-based part preserves the URL's last segment",
			input:    DisplayPart{Type: DisplayPartTypeImage, URL: "https://example.com/path/cat.jpg?token=abc", MimeType: "image/jpeg"},
			wantType: DisplayPartTypeImage,
			wantMime: "image/jpeg",
			wantFile: "cat.jpg",
		},
		{
			name:     "data with explicit mimeType skips detection",
			input:    DisplayPart{Data: []byte("not really png"), MimeType: "image/png"},
			wantType: DisplayPartTypeImage,
			wantMime: "image/png",
			wantFile: "image.png",
		},
		{
			name:     "empty part stays empty",
			input:    DisplayPart{},
			wantType: "",
			wantMime: "",
			wantFile: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.registryFilename {
				// Synthesized names use the host registry's first extension,
				// which must map back to this exact media type.
				extensions, err := mime.ExtensionsByType(tt.wantMime)
				if err != nil || len(extensions) == 0 {
					t.Fatalf("MIME extensions for %q: %v, %v", tt.wantMime, extensions, err)
				}
				mediaType, _, err := mime.ParseMediaType(mime.TypeByExtension(extensions[0]))
				if err != nil || mediaType != tt.wantMime {
					t.Fatalf("extension %q maps to %q (%v), want %q", extensions[0], mediaType, err, tt.wantMime)
				}
				tt.wantFile = string(tt.wantType) + extensions[0]
			}
			p := tt.input
			resolveDisplayPart(&p)
			if p.Type != tt.wantType {
				t.Errorf("Type = %q, want %q", p.Type, tt.wantType)
			}
			if p.MimeType != tt.wantMime {
				t.Errorf("MimeType = %q, want %q", p.MimeType, tt.wantMime)
			}
			if p.Filename != tt.wantFile {
				t.Errorf("Filename = %q, want %q", p.Filename, tt.wantFile)
			}
			resolveDisplayPart(&p)
			if p.Type != tt.wantType || p.MimeType != tt.wantMime || p.Filename != tt.wantFile {
				t.Errorf("repeated resolution changed type, MIME or filename: %+v", p)
			}
		})
	}
}
