package models

import "encoding/json"

// GuardrailWordReplacement is one brand-vocabulary swap — never say From,
// say To instead (e.g. "BHK" -> "Bedroom/BR").
type GuardrailWordReplacement struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// GuardrailsConfig is a per-organization, structured "what the bot can/can't
// say" policy — an admin-editable alternative to hand-writing these same
// rules into the free-text ai_system_prompt. Stored as JSONB on
// ChatbotSettings.Guardrails; see ParseGuardrails/ToJSONB for the round trip.
type GuardrailsConfig struct {
	WordReplacements     []GuardrailWordReplacement `json:"word_replacements"`
	BannedTopics         []string                   `json:"banned_topics"`
	SalesRoutingKeywords []string                   `json:"sales_routing_keywords"`
	NeverGuess           bool                       `json:"never_guess"`
	ExtraRules           string                     `json:"extra_rules"`
	// FactCheckEnabled turns on a deterministic post-generation check: numeric
	// claims (price, BHK/bedroom count, area, floors) in the AI's draft reply
	// must appear in the retrieved context, or the reply is regenerated/
	// replaced with an honest "not confirmed" message instead of a guess. Off
	// by default — an admin opts in per org after confirming it doesn't
	// over-trigger on their own KB's formatting.
	FactCheckEnabled bool `json:"fact_check_enabled"`
}

// ParseGuardrails decodes the JSONB column into a typed config. A nil or
// empty column (the common case — most orgs won't configure guardrails)
// decodes to the zero value, which every consumer treats as "no guardrails".
func ParseGuardrails(raw JSONB) GuardrailsConfig {
	var cfg GuardrailsConfig
	if raw == nil {
		return cfg
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(b, &cfg)
	return cfg
}

// ToJSONB encodes the config back into the JSONB shape for persistence.
func (g GuardrailsConfig) ToJSONB() JSONB {
	b, err := json.Marshal(g)
	if err != nil {
		return JSONB{}
	}
	var m JSONB
	if err := json.Unmarshal(b, &m); err != nil {
		return JSONB{}
	}
	return m
}
