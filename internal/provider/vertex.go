package provider

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// Resolve ADC lazily so credential errors only affect Vertex requests.
// Only local service-account and user credentials with Google's token
// endpoint are supported. Do not follow arbitrary URLs from the file.
func vertexToken(ctx context.Context, path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("google-vertex: cannot read GOOGLE_APPLICATION_CREDENTIALS")
	}
	var cfg struct {
		Type     google.CredentialsType `json:"type"`
		TokenURI string                 `json:"token_uri"`
	}
	if json.Unmarshal(raw, &cfg) != nil || (cfg.Type != google.ServiceAccount && cfg.Type != google.AuthorizedUser) || (cfg.TokenURI != "" && cfg.TokenURI != google.JWTTokenURL) {
		return "", errors.New("google-vertex: invalid or unsupported ADC file")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, oauth2.HTTPClient, providerClient(nil))
	creds, err := google.CredentialsFromJSONWithType(ctx, raw, cfg.Type, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return "", errors.New("google-vertex: invalid ADC credentials")
	}
	tok, err := creds.TokenSource.Token()
	if err != nil {
		return "", errors.New("google-vertex: ADC token exchange failed")
	}
	return tok.AccessToken, nil
}
