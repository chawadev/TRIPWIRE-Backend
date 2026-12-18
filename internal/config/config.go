// Package config loads runtime configuration from environment variables.
package config

import (
	"os"
	"strings"
)

// Config holds every knob the server needs, resolved once at startup.
type Config struct {
	// Port the HTTP server listens on (normalised to ":8080" form).
	Port string

	// AppEnv is the deployment environment (development, staging, production).
	AppEnv string

	// MongoURI is the full MongoDB connection string, e.g.
	// "mongodb://localhost:27017" or an Atlas "mongodb+srv://..." URI.
	MongoURI string

	// MongoDB is the database name inside the cluster.
	MongoDB string

	// Atlassian/Jira credentials. JiraBaseURL is the site root
	// (e.g. https://yoursite.atlassian.net) — the client appends
	// /rest/api/{JiraAPIVersion}/... itself.
	JiraBaseURL    string
	JiraEmail      string
	JiraAPIToken   string
	JiraProjectKey string
	JiraAPIVersion string

	// AI provider credentials (Gemini) — reserved for upcoming features.
	GeminiAPIKey string
	GeminiModel  string

	// ForgeSharedSecret authenticates Forge resolver → backend calls. When
	// set, every API request must carry it (X-Tripwire-Secret) plus the
	// installation's cloudId. When empty AND AppEnv=="development", requests
	// fall back to the X-Dev-Tenant-Id header / "local" tenant — this path is
	// impossible in production because production always sets the secret.
	ForgeSharedSecret string

	// LogLevel is the minimum slog level: debug|info|warn|error.
	LogLevel string

	// LogFormat is "text" (human-readable, dev) or "json" (aggregators).
	// Defaults to text in development, json otherwise.
	LogFormat string
}

// Load reads configuration from the environment, applying defaults where
// sensible. It deliberately does not fail on missing values here — callers
// validate what they actually need.
func Load() Config {
	appEnv := envOr("APP_ENV", "development")
	logFormat := envOr("LOG_FORMAT", "")
	if logFormat == "" {
		if appEnv == "development" {
			logFormat = "text"
		} else {
			logFormat = "json"
		}
	}

	return Config{
		Port:              normalizePort(envOr("PORT", "8080")),
		AppEnv:            appEnv,
		MongoURI:          firstEnv("MONGODB_URI", "MONGO_URI", "mongodb://localhost:27017"),
		MongoDB:           firstEnv("MONGODB_DATABASE", "MONGO_DB", "tripwire"),
		JiraBaseURL:       firstEnv("ATLASSIAN_BASE_URL", "JIRA_BASE_URL", ""),
		JiraEmail:         firstEnv("ATLASSIAN_EMAIL", "JIRA_EMAIL", ""),
		JiraAPIToken:      firstEnv("ATLASSIAN_API_TOKEN", "JIRA_API_TOKEN", ""),
		JiraProjectKey:    envOr("JIRA_PROJECT_KEY", ""),
		JiraAPIVersion:    envOr("JIRA_API_VERSION", "3"),
		GeminiAPIKey:      envOr("GEMINI_API_KEY", ""),
		GeminiModel:       envOr("GEMINI_MODEL", ""),
		ForgeSharedSecret: envOr("FORGE_SHARED_SECRET", ""),
		LogLevel:          envOr("LOG_LEVEL", "info"),
		LogFormat:         logFormat,
	}
}

// JiraConfigured reports whether enough Jira credentials exist to build a
// client. Routes for the integration are only registered when this is true.
func (c Config) JiraConfigured() bool {
	return c.JiraBaseURL != "" && c.JiraEmail != "" && c.JiraAPIToken != ""
}

// GeminiConfigured reports whether the Gemini API key is present. The
// discovery sync endpoint is only registered when this is true.
func (c Config) GeminiConfigured() bool {
	return c.GeminiAPIKey != ""
}

// normalizePort accepts "8080" or ":8080" and always returns ":8080" form.
func normalizePort(p string) string {
	if !strings.HasPrefix(p, ":") {
		return ":" + p
	}
	return p
}

// envOr returns the env var value, or fallback when unset/empty.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// firstEnv returns the first non-empty value among the given keys.
func firstEnv(keys ...string) string {
	// last element is the fallback default
	for _, k := range keys[:len(keys)-1] {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return keys[len(keys)-1]
}
