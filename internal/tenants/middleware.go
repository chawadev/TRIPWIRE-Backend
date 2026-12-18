package tenants

import (
	"crypto/subtle"
	"net/http"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/util"
)

// Header names the Forge resolver proxy sends on every backend call. The
// values originate from Forge's trusted request context (cloudId etc.), so
// they are only honoured when accompanied by the shared secret — a browser
// can forge headers but cannot know the secret.
const (
	HeaderSecret         = "X-Tripwire-Secret"
	HeaderCloudID        = "X-Forge-Cloud-Id"
	HeaderInstallationID = "X-Forge-Installation-Id"
	HeaderSiteURL        = "X-Forge-Site-Url"
	HeaderSiteName       = "X-Forge-Site-Name"
	// HeaderDevTenant is the development-only escape hatch. It is ignored
	// entirely when APP_ENV is not "development".
	HeaderDevTenant = "X-Dev-Tenant-Id"
)

// DevTenantID is the tenant id used for local development when no
// X-Dev-Tenant-Id header is supplied.
const DevTenantID = "local"

// Resolve is the tenant middleware. It runs on every API request and:
//
//  1. Authenticates the caller. Two modes:
//     - Forge mode: caller presents FORGE_SHARED_SECRET plus X-Forge-Cloud-Id.
//     The tenant is auto-registered on first contact and rejected when its
//     status is "uninstalled". A wrong secret is always rejected.
//     - Dev mode: APP_ENV=development and the caller sent no secret (local
//     Vite frontend) → the X-Dev-Tenant-Id header (default "local") selects
//     the tenant. In production a missing secret is a 401, never a fallback.
//  2. Stores the tenant id on the request context for repositories.
//
// repo may be nil only in tests; production always wires it.
func Resolve(repo *Repository, sharedSecret, appEnv string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Liveness probe must stay unauthenticated so orchestrators (Azure
		// Container Apps, Docker healthchecks) can reach it.
		if c.Request.URL.Path == "/healthz" {
			c.Next()
			return
		}

		tenantID := ""

		provided := c.GetHeader(HeaderSecret)
		if sharedSecret != "" && provided != "" {
			// --- Forge-authenticated mode ---
			// The resolver always sends the secret; a wrong value is rejected
			// even in development so auth bugs surface immediately.
			if subtle.ConstantTimeCompare([]byte(provided), []byte(sharedSecret)) != 1 {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
				return
			}
			tenantID = c.GetHeader(HeaderCloudID)
			if tenantID == "" {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "missing forge cloud id"})
				return
			}
			if repo != nil {
				t := &Tenant{
					ID:             tenantID,
					InstallationID: c.GetHeader(HeaderInstallationID),
					SiteURL:        c.GetHeader(HeaderSiteURL),
					SiteName:       c.GetHeader(HeaderSiteName),
				}
				if err := repo.Upsert(c.Request.Context(), t); err != nil {
					util.Error("tenant upsert failed", "tenant", tenantID, "error", err)
					c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "tenant registration failed"})
					return
				}
				full, err := repo.FindByID(c.Request.Context(), tenantID)
				if err != nil {
					util.Error("tenant lookup failed", "tenant", tenantID, "error", err)
					c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "tenant lookup failed"})
					return
				}
				if full != nil && full.Status == StatusUninstalled {
					c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "installation has been removed"})
					return
				}
			}
		} else if appEnv == "development" {
			// --- Local development mode ---
			// Reached when no shared secret is configured at all, or (in dev
			// only) when the caller simply didn't send one — e.g. the local
			// Vite frontend. In production a configured secret with no
			// header falls through to 401 below.
			tenantID = c.GetHeader(HeaderDevTenant)
			if tenantID == "" {
				tenantID = DevTenantID
			}
			if repo != nil {
				// Keep a tenant doc so tenant-scoped queries have a parent.
				_ = repo.Upsert(c.Request.Context(), &Tenant{ID: tenantID, SiteName: "Local development"})
			}
		} else if sharedSecret != "" {
			// Secret is configured but the caller didn't present it — only
			// reachable outside development (dev falls through above).
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing credentials"})
			return
		} else {
			// --- Misconfigured production: no auth possible ---
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "tenant authentication not configured"})
			return
		}

		c.Request = c.Request.WithContext(WithTenant(c.Request.Context(), tenantID))
		c.Set("tenantID", tenantID)
		c.Next()
	}
}
