package handlers

import (
	"context"
	"time"

	"github.com/shridarpatil/whatomate/internal/models"
)

// DataConnectionHealthChecker periodically re-tests every org's data
// connections (Qdrant/Postgres vector stores backing their knowledge bases)
// so a connection that goes down or gets repointed (as happened with the
// Qdrant URL migration) shows up as failed without anyone having to click
// "Test Connection" manually.
type DataConnectionHealthChecker struct {
	app      *App
	interval time.Duration
	stopCh   chan struct{}
}

func NewDataConnectionHealthChecker(app *App, interval time.Duration) *DataConnectionHealthChecker {
	return &DataConnectionHealthChecker{
		app:      app,
		interval: interval,
		stopCh:   make(chan struct{}),
	}
}

func (c *DataConnectionHealthChecker) Start(ctx context.Context) {
	c.app.Log.Info("Data connection health checker started", "interval", c.interval)

	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			c.app.Log.Info("Data connection health checker stopped by context")
			return
		case <-c.stopCh:
			c.app.Log.Info("Data connection health checker stopped")
			return
		case <-ticker.C:
			c.checkAll(ctx)
		}
	}
}

func (c *DataConnectionHealthChecker) Stop() {
	select {
	case <-c.stopCh:
	default:
		close(c.stopCh)
	}
}

// checkAll re-tests every data connection across every organization. Each
// connection's own result is persisted independently, so one slow/broken
// connection can't block the rest of the run.
func (c *DataConnectionHealthChecker) checkAll(ctx context.Context) {
	var connections []models.DataConnection
	if err := c.app.DB.Find(&connections).Error; err != nil {
		c.app.Log.Error("Failed to list data connections for health check", "error", err)
		return
	}

	for i := range connections {
		conn := connections[i]
		prevStatus := conn.Status
		if err := c.app.pingAndRecordDataConnection(ctx, &conn); err != nil {
			c.app.Log.Warn("Data connection health check failed",
				"connection_id", conn.ID, "organization_id", conn.OrganizationID,
				"name", conn.Name, "error", err)
		} else if prevStatus != models.DataConnectionStatusOK {
			c.app.Log.Info("Data connection recovered",
				"connection_id", conn.ID, "organization_id", conn.OrganizationID, "name", conn.Name)
		}
	}
}
