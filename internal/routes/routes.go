// Package routes is the top-level HTTP routing layer. It groups all API
// endpoints under /api/v1 and delegates each domain to its own package,
// where the domain-specific routes live (e.g. internal/decisions/routes.go).
package routes

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/discovery"
	"tripwireserver/internal/findings"
	"tripwireserver/internal/integrations/jira"
	"tripwireserver/internal/jobs"
	"tripwireserver/internal/monitor"
	"tripwireserver/internal/notify"
	"tripwireserver/internal/tenants"
	"tripwireserver/internal/tripwires"
)

// Deps carries everything route registration needs. Add new domain services
// here as they are implemented. Handlers may be nil when their backing
// credentials aren't configured — their routes are then skipped.
type Deps struct {
	Decisions *decisions.Handler
	// Jira is nil when Atlassian credentials are not configured.
	Jira *jira.Handler
	// Discovery is nil when MongoDB or required integrations are missing;
	// its /discovery routes are skipped but /integrations/jira/sync still
	// registers if Jira is configured (it returns 503 without Gemini).
	Discovery *discovery.Handler
	// Tripwires is nil only if the decisions service is missing; generation
	// additionally needs Gemini (503 without it).
	Tripwires *tripwires.Handler
	// Tenants exposes installation lifecycle endpoints (current project,
	// uninstall). Nil only if MongoDB is unavailable.
	Tenants *tenants.Handler
	// Findings is nil only if the decisions service is missing — findings
	// are embedded on decision documents.
	Findings *findings.Handler
	// Monitor adds POST /tripwires/evaluate — manual evaluation sharing the
	// scheduler's engine. Nil only if the monitor couldn't be constructed.
	Monitor *monitor.Handler
	// Notify exposes notification-queue admin endpoints (list + retry).
	Notify *notify.Handler
	// Jobs exposes GET /jobs/status — live progress of background pipelines
	// (sync, post-confirm generation, evaluation) for the frontend banner.
	Jobs *jobs.Handler
}

// Register wires all routes onto the engine. Middleware is applied by the
// caller (main) before this runs.
func Register(r *gin.Engine, deps Deps) {
	// Liveness probe — useful for Docker/healthchecks and quick manual checks.
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	// All product APIs are versioned under /api/v1.
	v1 := r.Group("/api/v1")

	// Domain groups. Each domain owns its route table in its own package.
	decisions.RegisterRoutes(v1.Group("/decisions"), deps.Decisions)
	if deps.Findings != nil {
		findings.RegisterRoutes(v1.Group("/findings"), deps.Findings)
	}
	if deps.Tripwires != nil {
		tripwires.RegisterRoutes(v1.Group("/tripwires"), deps.Tripwires)
	}
	if deps.Discovery != nil {
		discovery.RegisterRoutes(v1.Group("/discovery"), deps.Discovery)
	}
	if deps.Tenants != nil {
		tenants.RegisterRoutes(v1.Group("/tenants"), deps.Tenants)
	}
	if deps.Monitor != nil {
		monitor.RegisterRoutes(v1.Group("/tripwires"), deps.Monitor)
		// Decision-scoped evaluation — same engine, one decision. Used by
		// the MCP evaluate_decision tool; also handy for the UI later.
		v1.POST("/decisions/:id/evaluate", deps.Monitor.EvaluateDecision)
	}
	if deps.Notify != nil {
		notify.RegisterRoutes(v1.Group("/notifications"), deps.Notify)
	}
	if deps.Jobs != nil {
		v1.GET("/jobs/status", deps.Jobs.Status)
	}

	// Third-party integrations. Jira routes only exist when credentials
	// are configured (see config.Config.JiraConfigured).
	if deps.Jira != nil {
		jira.RegisterRoutes(v1.Group("/integrations/jira"), deps.Jira)

		// The sync endpoint fetches Jira data but produces discovery
		// candidates, so the handler lives in the discovery domain.
		if deps.Discovery != nil {
			v1.POST("/integrations/jira/sync", deps.Discovery.Sync)
		}
	}

	// TODO: add remaining domains from frontend/API.md as they are built:
	//   tripwires.RegisterRoutes(v1.Group("/tripwires"), ...)
	//   findings.RegisterRoutes(v1.Group("/findings"), ...)
	//   dashboard.RegisterRoutes(v1.Group("/dashboard"), ...)
	//   debt.RegisterRoutes(v1.Group("/decision-debt"), ...)
}
