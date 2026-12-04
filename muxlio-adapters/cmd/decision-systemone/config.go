package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-adapters/decision"
)

const secretSlot = "decision_api_key"

type configuration struct {
	provider      decision.Provider
	endpoint      *url.URL
	authMode      string
	credentialEnv string
	routing       *providerRouting
}

type providerRouting struct {
	Only           []string `json:"only,omitempty"`
	Order          []string `json:"order,omitempty"`
	Ignore         []string `json:"ignore,omitempty"`
	AllowFallbacks bool     `json:"allow_fallbacks"`
}

var (
	envName      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	bearerToken  = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
	providerSlug = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

func loadConfiguration() (configuration, error) {
	cfg := configuration{
		provider: decision.Provider{
			Protocol:     decision.Protocol(os.Getenv("DECISION_PROVIDER")),
			DefaultModel: os.Getenv("DECISION_MODEL"),
			MaxBodyBytes: maxRequestBytes,
		},
		authMode:      os.Getenv("DECISION_AUTH_MODE"),
		credentialEnv: os.Getenv("DECISION_CREDENTIAL_ENV"),
	}
	switch cfg.provider.Protocol {
	case decision.Ollama, decision.TypeSafe, decision.OpenRouter:
	default:
		return cfg, errors.New("invalid decision provider configuration")
	}
	if err := cfg.validateModel(cfg.provider.DefaultModel); err != nil {
		return cfg, err
	}

	rawURL := os.Getenv("DECISION_ENDPOINT")
	endpoint, err := url.Parse(rawURL)
	if err != nil || endpoint.Hostname() == "" || endpoint.Opaque != "" || endpoint.User != nil ||
		strings.ContainsAny(rawURL, "?#") || endpoint.Path == "" {
		return cfg, errors.New("invalid decision endpoint configuration")
	}
	if strings.HasSuffix(endpoint.Host, ":") {
		return cfg, errors.New("invalid decision endpoint port")
	}
	if port := endpoint.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return cfg, errors.New("invalid decision endpoint port")
		}
	}
	ip, _ := netip.ParseAddr(endpoint.Hostname())
	loopback := ip.Zone() == "" && ip.Unmap().IsLoopback()
	if (endpoint.Scheme != "https" && !(endpoint.Scheme == "http" && loopback)) ||
		(cfg.provider.Protocol == decision.Ollama && !loopback) {
		return cfg, errors.New("decision endpoint violates transport policy")
	}
	cfg.endpoint = endpoint

	switch cfg.authMode {
	case "none":
		if cfg.credentialEnv != "" {
			return cfg, errors.New("decision credential configuration requires bearer mode")
		}
	case "bearer":
		if cfg.credentialEnv != "" && (!envName.MatchString(cfg.credentialEnv) ||
			strings.HasPrefix(cfg.credentialEnv, "MUXLIO_") ||
			strings.HasPrefix(cfg.credentialEnv, "DECISION_")) {
			return cfg, errors.New("invalid decision credential source")
		}
	default:
		return cfg, errors.New("invalid decision authentication mode")
	}

	if raw := os.Getenv("DECISION_OPENROUTER_ROUTING"); raw != "" {
		if cfg.provider.Protocol != decision.OpenRouter {
			return cfg, errors.New("invalid decision provider routing configuration")
		}
		cfg.routing = &providerRouting{}
		if !validRouting(raw, cfg.routing) {
			return cfg, errors.New("invalid decision provider routing configuration")
		}
	}
	return cfg, nil
}

func validRouting(raw string, routing *providerRouting) bool {
	if len(raw) > 16<<10 || decision.ValidateJSON([]byte(raw)) != nil || !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return false
	}
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(routing) != nil || routing.AllowFallbacks {
		return false
	}
	for _, list := range [][]string{routing.Only, routing.Order, routing.Ignore} {
		for _, slug := range list {
			if !providerSlug.MatchString(slug) {
				return false
			}
		}
	}
	return true
}

func (cfg configuration) validateModel(model string) error {
	// Use the shared operator model ID grammar for the effective model too.
	policy := contract.AuthorizationPolicy{Mode: "restricted", Network: "allowed", Isolation: "native", AllowedModels: []string{model}}
	if policy.Validate() != nil {
		return errors.New("invalid decision model")
	}
	name := strings.ToLower(model)
	if cfg.provider.Protocol == decision.Ollama &&
		(strings.Contains(name, ":cloud") || strings.Contains(name, "-cloud") || strings.HasPrefix(name, "cloud/")) {
		return errors.New("decision Ollama requires an installed local model")
	}
	if cfg.provider.Protocol == decision.OpenRouter && strings.EqualFold(strings.Split(name, ":")[0], "openrouter/auto") {
		return errors.New("decision requires an explicit OpenRouter model")
	}
	return nil
}

func (cfg configuration) credential(secrets map[string]string) (string, error) {
	slot, supplied := secrets[secretSlot]
	token := slot
	if cfg.credentialEnv != "" {
		token = os.Getenv(cfg.credentialEnv)
	}
	if cfg.authMode == "none" && !supplied {
		return "", nil
	}
	if cfg.authMode != "bearer" || (cfg.credentialEnv != "" && supplied) ||
		len(token) > 8<<10 || !bearerToken.MatchString(token) {
		return "", errors.New("decision bearer credential is unavailable or invalid")
	}
	return token, nil
}
