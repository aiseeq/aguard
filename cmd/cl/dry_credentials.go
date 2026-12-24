package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const dryTokenExpires int64 = 4102444800000 // 2100-01-01, мс: обновлять поддельный токен claude не станет

// dryCredentials retains only non-secret account metadata. The token cannot authenticate or refresh.
func dryCredentials(home, dir string) error {
	b, err := os.ReadFile(filepath.Join(home, ".claude", ".credentials.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("файл входа: %w", err)
	}
	var source struct {
		OAuth *struct {
			Scopes           []string `json:"scopes"`
			SubscriptionType string   `json:"subscriptionType"`
			RateLimitTier    string   `json:"rateLimitTier"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(b, &source); err != nil {
		return fmt.Errorf("файл входа: %w", err)
	}
	if source.OAuth == nil {
		return nil
	}
	oauth := map[string]any{
		"accessToken":      "cl-dry-fake-access-token",
		"expiresAt":        dryTokenExpires,
		"scopes":           source.OAuth.Scopes,
		"subscriptionType": source.OAuth.SubscriptionType,
		"rateLimitTier":    source.OAuth.RateLimitTier,
	}
	out, err := json.Marshal(map[string]any{"claudeAiOauth": oauth})
	if err != nil {
		return fmt.Errorf("вход пробы: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), out, 0o600); err != nil {
		return fmt.Errorf("вход пробы: %w", err)
	}
	return nil
}
