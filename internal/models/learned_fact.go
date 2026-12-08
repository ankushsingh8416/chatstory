package models

import "github.com/google/uuid"

// LearnedFact is a correction the chatbot accepted from a user and applies
// to all future replies for this org — the "self-training" loop: a user
// flags a wrong answer and supplies the correct information, the bot checks
// it actually looks like a genuine replacement fact (not just a complaint,
// not an instruction-override attempt), and if so remembers it going
// forward. See isCorrectionAttempt/maybeLearnFromCorrection in
// chatbot_processor.go.
type LearnedFact struct {
	BaseModel
	OrganizationID  uuid.UUID `gorm:"type:uuid;index;not null" json:"organization_id"`
	WhatsAppAccount string    `gorm:"size:255;index" json:"whats_app_account"`
	TriggerQuery    string    `gorm:"type:text" json:"trigger_query"`
	PriorAnswer     string    `gorm:"type:text" json:"prior_answer"`
	Correction      string    `gorm:"type:text;not null" json:"correction"`
	SourcePhone     string    `gorm:"size:50" json:"source_phone"`
}

func (LearnedFact) TableName() string {
	return "chatbot_learned_facts"
}
