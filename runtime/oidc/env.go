package oidc

import (
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// ConfigFromEnv reads
//
//	OIDC_ISSUER, OIDC_CLIENT_ID, OIDC_CLIENT_SECRET, OIDC_REDIRECT_URL
//	OIDC_SCOPES                 separated by spaces
//	OIDC_POST_LOGIN_REDIRECT, OIDC_POST_LOGOUT_REDIRECT
//	SESSION_ENC_KEY             the Keys in base64, separated by commas
//	SESSION_IDLE, SESSION_ABSOLUTE   durations like 8h
//	SESSION_ALLOWED_ORIGINS     separated by commas
//	SESSION_INSECURE            true for plain HTTP in development
//
// What is not set stays empty. New says what is missing.
func ConfigFromEnv() (Config, error) {
	c := Config{
		Issuer:             os.Getenv("OIDC_ISSUER"),
		ClientID:           os.Getenv("OIDC_CLIENT_ID"),
		ClientSecret:       os.Getenv("OIDC_CLIENT_SECRET"),
		RedirectURL:        os.Getenv("OIDC_REDIRECT_URL"),
		Scopes:             strings.Fields(os.Getenv("OIDC_SCOPES")),
		PostLoginRedirect:  os.Getenv("OIDC_POST_LOGIN_REDIRECT"),
		PostLogoutRedirect: os.Getenv("OIDC_POST_LOGOUT_REDIRECT"),
	}
	for i, text := range list("SESSION_ENC_KEY") {
		key, err := base64.StdEncoding.DecodeString(text)
		if err != nil || len(key) != 32 {
			return c, fmt.Errorf("oidc: SESSION_ENC_KEY: key %d is not 32 bytes in base64 (openssl rand -base64 32)", i+1)
		}
		c.Keys = append(c.Keys, key)
	}
	c.Sessions.AllowedOrigins = list("SESSION_ALLOWED_ORIGINS")
	for name, value := range map[string]*time.Duration{"SESSION_IDLE": &c.Sessions.Idle, "SESSION_ABSOLUTE": &c.Sessions.Absolute} {
		if text := os.Getenv(name); text != "" {
			d, err := time.ParseDuration(text)
			if err != nil || d <= 0 {
				return c, fmt.Errorf("oidc: %s: %q is not a duration like 8h", name, text)
			}
			*value = d
		}
	}
	if text := os.Getenv("SESSION_INSECURE"); text != "" {
		var err error
		if c.Sessions.Insecure, err = strconv.ParseBool(text); err != nil {
			return c, fmt.Errorf("oidc: SESSION_INSECURE: %q is neither true nor false", text)
		}
	}
	return c, nil
}

func list(name string) (values []string) {
	for v := range strings.SplitSeq(os.Getenv(name), ",") {
		if v = strings.TrimSpace(v); v != "" {
			values = append(values, v)
		}
	}
	return values
}
