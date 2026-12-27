package main

import (
	"encoding/json"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

type hostConfig struct {
	OAuthModelAlias map[string][]modelAlias
	ExcludedModels  map[string][]string
}
type modelAlias struct{ Name, Alias string }

type modelRequest struct{ Host hostConfig }
type modelResponse struct {
	Provider string
	Models   []modelInfo
}

type modelInfo struct {
	ID, Object, OwnedBy, Type, DisplayName, Name string
	SupportedParameters                          []string
	SupportedInputModalities                     []string
	SupportedOutputModalities                    []string
	UserDefined                                  bool
}

type authParseRequest struct {
	Provider, FileName string
	RawJSON            []byte
}
type authParseResponse struct {
	Handled bool
	Auth    authData
}
type authData struct {
	Provider, ID, FileName, Label, Prefix, ProxyURL string
	Disabled                                        bool
	StorageJSON                                     []byte
	Metadata                                        map[string]any
	Attributes                                      map[string]string
}
type authRefreshRequest struct {
	AuthID      string
	StorageJSON []byte
	Metadata    map[string]any
	Attributes  map[string]string
}

// advertisedModels applies the host's aliases and exclusions to the configured
// client-visible IDs. A disabled plugin advertises nothing. With model-routes,
// host aliases are ignored: the host does not resolve them for API-key
// accounts, so a call using one would match no route.
func advertisedModels(cfg pluginConfig, host hostConfig) []modelInfo {
	models := []modelInfo{}
	if !cfg.enabled {
		return models
	}
	excluded := host.ExcludedModels[providerID]
	add := func(id, name string) {
		if id == "" || excludedModel(id, excluded) || slices.ContainsFunc(models, func(m modelInfo) bool { return m.ID == id }) {
			return
		}
		models = append(models, modelInfo{
			ID: id, Object: "model", OwnedBy: providerID, Type: providerID, DisplayName: id, Name: name,
			SupportedParameters:       []string{"tools"},
			SupportedInputModalities:  []string{"text"},
			SupportedOutputModalities: []string{"text"},
			UserDefined:               true,
		})
	}
	for _, id := range cfg.models {
		if excludedModel(id, excluded) {
			continue
		}
		add(id, "")
		if cfg.routes != nil {
			continue
		}
		for _, alias := range host.OAuthModelAlias[providerID] {
			if alias.Name == id {
				add(alias.Alias, id)
			}
		}
	}
	return models
}

func excludedModel(model string, patterns []string) bool {
	model = strings.ToLower(model)
	for _, pattern := range patterns {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		if pattern == model {
			return true
		}
		if matched, err := path.Match(pattern, model); err == nil && matched {
			return true
		}
	}
	return false
}

func parseAuth(request authParseRequest) (authParseResponse, *nativeabi.Error) {
	var data map[string]any
	if json.Unmarshal(request.RawJSON, &data) != nil {
		return authParseResponse{}, nil
	}
	if !strings.EqualFold(request.Provider, providerID) && !strings.EqualFold(stringValue(data, "type", "provider"), providerID) {
		return authParseResponse{}, nil
	}
	account, err := resolveAccount("", nil, data, nil)
	if err != nil {
		// Report a broken file that names this provider instead of letting the
		// host register an account that can never work.
		return authParseResponse{}, err
	}
	attributes := map[string]string{"api_key": account.apiKey}
	if account.baseURL != "" {
		attributes["base_url"] = account.baseURL
	}
	disabled, _ := data["disabled"].(bool)
	return authParseResponse{Handled: true, Auth: authData{
		Provider: providerID,
		// Without an explicit ID the host derives a stable one from the path,
		// so rotating the key keeps the account identity.
		ID:          stringValue(data, "id"),
		FileName:    request.FileName,
		Label:       stringValue(data, "label"),
		Prefix:      stringValue(data, "prefix"),
		ProxyURL:    stringValue(data, "proxy_url"),
		Disabled:    disabled,
		StorageJSON: request.RawJSON,
		Metadata:    data,
		Attributes:  attributes,
	}}, nil
}

// account is one validated host-selected credential.
type account struct {
	baseURL string
	apiKey  string
	headers http.Header
}

// resolveAccount reads a credential from host storage, metadata and attributes,
// later sources winning. Environment-backed accounts carry only attributes.
// baseURL is the plugin-level default, used when the credential has none.
func resolveAccount(baseURL string, storage []byte, metadata map[string]any, attributes map[string]string) (account, *nativeabi.Error) {
	var stored map[string]any
	_ = json.Unmarshal(storage, &stored)
	var apiKey, accountURL string
	for _, source := range []map[string]any{stored, metadata} {
		if value := stringValue(source, "base_url", "baseURL", "api_base", "apiBase"); value != "" {
			accountURL = value
		}
		if value := stringValue(source, "api_key", "apiKey", "access_token", "access", providerID); value != "" {
			apiKey = value
		}
		if nested, ok := source[providerID].(map[string]any); ok {
			if value := stringValue(nested, "api_key", "apiKey", "access_token", "access"); value != "" {
				apiKey = value
			}
		}
	}
	if value := strings.TrimSpace(attributes["base_url"]); value != "" {
		accountURL = value
	}
	if value := strings.TrimSpace(attributes["api_key"]); value != "" {
		apiKey = value
	}

	if apiKey == "" {
		return account{}, credentialFailure("unauthorized", "credential has no API key")
	}
	if strings.ContainsFunc(apiKey, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return account{}, credentialFailure("invalid_credential", "credential API key contains invalid characters")
	}
	if accountURL != "" {
		normalized, err := normalizeBaseURL(accountURL)
		if err != nil {
			return account{}, credentialFailure("invalid_credential", "credential base URL "+err.Error())
		}
		baseURL = normalized
	}
	headers, ok := accountHeaders(apiKey, attributes)
	if !ok {
		return account{}, credentialFailure("invalid_credential", "credential has an invalid or reserved custom header")
	}
	return account{baseURL: baseURL, apiKey: apiKey, headers: headers}, nil
}

// reservedHeaders would change authentication, framing or response decoding.
// Headers set by accountHeaders itself are reserved too.
var reservedHeaders = map[string]bool{
	"Accept-Encoding": true, "Connection": true, "Content-Encoding": true, "Content-Length": true,
	"Expect": true, "Host": true, "Keep-Alive": true, "Proxy-Authorization": true, "Proxy-Connection": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

// accountHeaders adds the host's "header:<name>" attributes to the plugin's own.
func accountHeaders(apiKey string, attributes map[string]string) (http.Header, bool) {
	headers := http.Header{
		"Accept":        {"application/json, text/event-stream"},
		"Authorization": {"Bearer " + apiKey},
		"Content-Type":  {"application/json"},
	}
	for key, value := range attributes {
		if len(key) < len("header:") || !strings.EqualFold(key[:len("header:")], "header:") {
			continue
		}
		name := strings.TrimSpace(key[len("header:"):])
		if !validHeaderName(name) || strings.ContainsFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
			return nil, false
		}
		name = http.CanonicalHeaderKey(name)
		if _, exists := headers[name]; exists || reservedHeaders[name] {
			return nil, false
		}
		headers[name] = []string{value}
	}
	if headers["User-Agent"] == nil {
		headers["User-Agent"] = []string{"cpa-" + providerID + "/" + nativeabi.Version}
	}
	return headers, true
}

func validHeaderName(name string) bool {
	return name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", r))
	})
}

func stringValue(values map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := values[key].(string); ok {
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		}
	}
	return ""
}

func credentialFailure(code, message string) *nativeabi.Error {
	return &nativeabi.Error{Code: code, Message: message, HTTPStatus: http.StatusUnauthorized, Scope: "credential"}
}
