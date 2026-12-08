package handlers

import (
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// ListLearnedFacts returns the corrections the chatbot has learned from
// users for this org, most recent first — the Guardrails tab's "Learned
// Corrections" list, so an admin can see (and delete) what auto-learn has
// picked up even though it goes live without review.
func (a *App) ListLearnedFacts(r *fastglue.Request) error {
	orgID, err := a.getOrgID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var facts []models.LearnedFact
	if err := a.DB.Where("organization_id = ?", orgID).Order("created_at DESC").Limit(maxLearnedFacts).Find(&facts).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load learned corrections", nil, "")
	}
	return r.SendEnvelope(facts)
}

// DeleteLearnedFact removes one learned correction so it stops being
// applied to future replies.
func (a *App) DeleteLearnedFact(r *fastglue.Request) error {
	orgID, err := a.getOrgID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	id, err := parsePathUUID(r, "id", "learned fact")
	if err != nil {
		return nil
	}

	var fact models.LearnedFact
	if err := a.DB.Where("id = ? AND organization_id = ?", id, orgID).First(&fact).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Learned correction not found", nil, "")
	}
	if err := a.DB.Delete(&fact).Error; err != nil {
		a.Log.Error("Failed to delete learned fact", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to delete learned correction", nil, "")
	}
	return r.SendEnvelope(true)
}
