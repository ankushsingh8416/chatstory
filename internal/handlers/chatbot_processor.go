package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contactutil"
	"github.com/shridarpatil/whatomate/internal/crypto"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/vectorstore"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
)

func redactURLForLog(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<invalid_url>"
	}

	if parsed.Scheme == "" || parsed.Host == "" {
		return parsed.Path
	}

	return parsed.Scheme + "://" + parsed.Host + parsed.Path
}

func truncateLogValue(value string, maxLen int) string {
	if len(value) <= maxLen {
		return value
	}

	return value[:maxLen] + "...(truncated)"
}

// IncomingTextMessage represents a text, interactive, or media message from the webhook
type IncomingTextMessage struct {
	From       string `json:"from"`
	FromUserID string `json:"from_user_id,omitempty"` // BSUID
	To         string `json:"to,omitempty"`
	ID         string `json:"id"`
	Timestamp  string `json:"timestamp"`
	Type       string `json:"type"`
	Text       *struct {
		Body string `json:"body"`
	} `json:"text,omitempty"`
	Interactive *struct {
		Type        string `json:"type"`
		ButtonReply *struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"button_reply,omitempty"`
		ListReply *struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"list_reply,omitempty"`
		NFMReply *struct {
			ResponseJSON string `json:"response_json"`
			Body         string `json:"body"`
			Name         string `json:"name"`
		} `json:"nfm_reply,omitempty"`
		CallPermissionReply *struct {
			Response            string      `json:"response"`
			IsPermanent         bool        `json:"is_permanent"`
			ExpirationTimestamp json.Number `json:"expiration_timestamp,omitempty"`
			ResponseSource      string      `json:"response_source"`
		} `json:"call_permission_reply,omitempty"`
	} `json:"interactive,omitempty"`
	Image *struct {
		ID       string `json:"id"`
		MimeType string `json:"mime_type"`
		SHA256   string `json:"sha256"`
		Caption  string `json:"caption,omitempty"`
	} `json:"image,omitempty"`
	Document *struct {
		ID       string `json:"id"`
		MimeType string `json:"mime_type"`
		SHA256   string `json:"sha256"`
		Filename string `json:"filename,omitempty"`
		Caption  string `json:"caption,omitempty"`
	} `json:"document,omitempty"`
	Audio *struct {
		ID       string `json:"id"`
		MimeType string `json:"mime_type"`
	} `json:"audio,omitempty"`
	Video *struct {
		ID       string `json:"id"`
		MimeType string `json:"mime_type"`
		SHA256   string `json:"sha256"`
		Caption  string `json:"caption,omitempty"`
	} `json:"video,omitempty"`
	Sticker *struct {
		ID       string `json:"id"`
		MimeType string `json:"mime_type"`
		SHA256   string `json:"sha256"`
		Animated bool   `json:"animated,omitempty"`
	} `json:"sticker,omitempty"`
	Context *struct {
		From string `json:"from"`
		ID   string `json:"id"` // WhatsApp message ID being replied to
	} `json:"context,omitempty"`
	Reaction *struct {
		MessageID string `json:"message_id"` // WhatsApp message ID being reacted to
		Emoji     string `json:"emoji"`      // The emoji reaction (empty string = remove reaction)
	} `json:"reaction,omitempty"`
	// Order is present when a customer submits a cart built from a catalog
	// message — see handleIncomingOrder in orders.go.
	Order *struct {
		CatalogID    string `json:"catalog_id"`
		Text         string `json:"text,omitempty"`
		ProductItems []struct {
			ProductRetailerID string  `json:"product_retailer_id"`
			Quantity          int     `json:"quantity"`
			ItemPrice         float64 `json:"item_price"`
			Currency          string  `json:"currency"`
		} `json:"product_items"`
	} `json:"order,omitempty"`
	Location *struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Name      string  `json:"name,omitempty"`
		Address   string  `json:"address,omitempty"`
	} `json:"location,omitempty"`
	Button *struct {
		Text    string `json:"text"`
		Payload string `json:"payload"`
	} `json:"button,omitempty"`
	Contacts []struct {
		Name struct {
			FormattedName string `json:"formatted_name"`
			FirstName     string `json:"first_name,omitempty"`
			LastName      string `json:"last_name,omitempty"`
		} `json:"name"`
		Phones []struct {
			Phone string `json:"phone"`
			Type  string `json:"type,omitempty"`
		} `json:"phones,omitempty"`
	} `json:"contacts,omitempty"`
}

// processIncomingMessageFull processes incoming WhatsApp messages with chatbot logic
func (a *App) processIncomingMessageFull(phoneNumberID string, msg IncomingTextMessage, profileName string) {
	a.Log.Info("Processing incoming message",
		"phone_number_id", phoneNumberID,
		"from", msg.From,
		"type", msg.Type,
		"profile_name", profileName,
	)

	// Find the WhatsApp account by phone_number_id (use cache)
	account, err := a.getWhatsAppAccountCached(phoneNumberID)
	if err != nil {
		a.Log.Error("WhatsApp account not found", "phone_id", phoneNumberID, "error", err)
		return
	}

	// Handle reaction messages specially - they update existing messages, not create new ones
	if msg.Type == "reaction" && msg.Reaction != nil {
		a.handleIncomingReaction(account, msg.From, msg.Reaction.MessageID, msg.Reaction.Emoji, profileName)
		return
	}

	// Get or create contact (always do this for all incoming messages)
	contact, isNewContact, err := contactutil.GetOrCreateContact(a.DB, account.OrganizationID, msg.From, profileName)
	if err != nil {
		a.Log.Error("Failed to get or create contact", "from", msg.From, "error", err)
		return
	}

	// Store BSUID if provided and not already set
	if msg.FromUserID != "" && contact.BSUID != msg.FromUserID {
		a.DB.Model(contact).Update("bsuid", msg.FromUserID)
		contact.BSUID = msg.FromUserID
	}

	// Dispatch webhook if new contact was created
	if isNewContact {
		a.DispatchWebhook(account.OrganizationID, models.WebhookEventContactCreated, ContactEventData{
			ContactID:       contact.ID.String(),
			ContactPhone:    contact.PhoneNumber,
			ContactName:     contact.ProfileName,
			WhatsAppAccount: account.Name,
		})
	}

	// An order is a transactional event, not a conversational turn — capture
	// it and ask for a payment method, bypassing chatbot/flow dispatch
	// entirely (same reasoning as the reaction branch above).
	if msg.Type == "order" && msg.Order != nil {
		a.handleIncomingOrder(account, contact, msg)
		return
	}

	// Get message content - handle text, button replies, list replies, and media
	extracted := a.extractMessageContent(context.Background(), msg, account)
	messageText := extracted.Text
	messageType := extracted.Type
	buttonID := extracted.ButtonID
	mediaInfo := extracted.Media
	flowResponseData := extracted.FlowResponseData

	// Route the order payment-method choice before any chatbot/flow dispatch.
	if strings.HasPrefix(buttonID, "order_pay:") || strings.HasPrefix(buttonID, "order_cod:") {
		a.handleOrderPaymentChoice(account, contact, buttonID)
		return
	}

	// Save incoming message to messages table (always, even if chatbot is disabled)
	var replyToWAMID string
	if msg.Context != nil && msg.Context.ID != "" {
		replyToWAMID = msg.Context.ID
	}
	a.saveIncomingMessage(account, contact, msg.ID, messageType, messageText, mediaInfo, replyToWAMID)

	// Clear chatbot tracking since client has replied
	a.ClearContactChatbotTracking(contact.ID)

	// Check for active agent transfer - skip chatbot processing if transferred
	if a.hasActiveAgentTransfer(account.OrganizationID, contact.ID) {
		a.Log.Info("Contact has active agent transfer, skipping chatbot processing",
			"contact_id", contact.ID,
			"phone_number", contact.PhoneNumber)
		return
	}

	// Check if chatbot is enabled for this account (use cache)
	settings, err := a.getChatbotSettingsCached(account.OrganizationID, account.Name)
	if err != nil {
		a.Log.Error("Failed to load chatbot settings", "error", err, "account", account.Name, "org_id", account.OrganizationID)
		return
	}
	if !settings.IsEnabled {
		a.Log.Debug("Chatbot not enabled for this account, creating transfer for agent queue", "account", account.Name, "settings_id", settings.ID)
		// Create transfer to agent queue when chatbot is disabled
		a.createTransferToQueue(account, contact, models.TransferSourceChatbotDisabled)
		return
	}
	a.Log.Info("Chatbot settings loaded", "settings_id", settings.ID, "is_enabled", settings.IsEnabled, "ai_enabled", settings.AI.Enabled, "ai_provider", settings.AI.Provider, "default_response", settings.DefaultResponse)

	// Check business hours if enabled
	if settings.BusinessHours.Enabled && len(settings.BusinessHours.Hours) > 0 {
		if !a.isWithinBusinessHours(settings.BusinessHours.Hours) {
			// If automated responses are not allowed outside hours, send out-of-hours message and stop
			if !settings.BusinessHours.AllowAutomatedOutside {
				a.Log.Info("Outside business hours, sending out of hours message")
				if settings.BusinessHours.OutOfHoursMessage != "" {
					if err := a.sendAndSaveTextMessage(account, contact, settings.BusinessHours.OutOfHoursMessage); err != nil {
						a.Log.Error("Failed to send out of hours message", "error", err, "contact", contact.PhoneNumber)
					}
				}
				return
			}
			// AllowAutomatedOutsideHours is true, continue processing flows/keywords/AI
			a.Log.Info("Outside business hours but automated responses allowed, continuing")
		}
	}

	// Only process text and interactive messages for chatbot
	if messageText == "" {
		a.Log.Debug("Skipping message with no text content for chatbot", "type", msg.Type)
		return
	}

	a.Log.Info("Processing message", "text", messageText, "buttonID", buttonID, "from", msg.From)

	// Get or create active session for this contact
	session, isNewSession := a.getOrCreateSession(account.OrganizationID, contact.ID, account.Name, msg.From, settings.SessionTimeoutMins)

	// isNewSession is true both for a genuinely first-ever contact AND for
	// the session created right after a flow naturally completed (e.g. the
	// lead form's closing message) — getOrCreateSession only checks for an
	// *active* session, and a completed one doesn't count. Without this
	// distinction, the wildcard flow trigger and greeting would re-fire on
	// the very next message after someone just finished the lead-capture
	// flow, restarting the whole welcome menu mid-conversation. Only treat
	// it as "first message" for those two purposes when this contact has no
	// prior session at all.
	firstEverContact := isNewSession
	if isNewSession {
		var priorSessions int64
		a.DB.Model(&models.ChatbotSession{}).
			Where("contact_id = ? AND id != ?", contact.ID, session.ID).
			Count(&priorSessions)
		firstEverContact = priorSessions == 0
	}

	// Log incoming message to session
	a.logSessionMessage(session.ID, models.DirectionIncoming, messageText, "keyword_check")

	// A customer who just types their phone number into the chat (instead
	// of using the WhatsApp Flow form) is still a lead worth capturing —
	// act like an agent who'd pick that up, not one who waits for the form.
	a.maybeSyncLeadFromFreeText(account, contact, session, messageText)

	// An AI-only conversation (never touching a flow's project-selection
	// buttons) still often names the project early — "tell me about The
	// Bungalows" — several turns before any contact details come in. Catch
	// that mention now so the lead eventually captured from this session
	// isn't tagged project-less.
	a.detectProjectInterest(session, messageText)

	// Check for transfer keyword BEFORE sending greeting (transfer takes priority)
	keywordResponse, keywordMatched := a.matchKeywordRules(account.OrganizationID, account.Name, messageText)
	if keywordMatched && keywordResponse.ResponseType == models.ResponseTypeTransfer {
		a.Log.Info("Transfer keyword matched", "response", keywordResponse.Body)
		// Check business hours - if outside hours, send out of hours message instead
		if settings.BusinessHours.Enabled && len(settings.BusinessHours.Hours) > 0 {
			if !a.isWithinBusinessHours(settings.BusinessHours.Hours) {
				a.Log.Info("Outside business hours, sending out of hours message instead of transfer")
				if settings.BusinessHours.OutOfHoursMessage != "" {
					if err := a.sendAndSaveTextMessage(account, contact, settings.BusinessHours.OutOfHoursMessage); err != nil {
						a.Log.Error("Failed to send out of hours message", "error", err, "contact", contact.PhoneNumber)
					}
				}
				return
			}
		}
		// Within business hours - send transfer message and create transfer
		if keywordResponse.Body != "" {
			if err := a.sendAndSaveTextMessage(account, contact, keywordResponse.Body); err != nil {
				a.Log.Error("Failed to send transfer message", "error", err, "contact", contact.PhoneNumber)
			}
		}
		a.createTransferFromKeyword(account, contact)
		return
	}

	// Check if user is in an active flow. After Phase 4.2 every flow has
	// a v2 Graph populated; any flow without one is a misconfiguration
	// (manual DB edit or failed backfill) — log and exit cleanly.
	if session.CurrentFlowID != nil {
		flow, err := a.getChatbotFlowByIDCached(account.OrganizationID, *session.CurrentFlowID)
		if err != nil || flow == nil {
			a.Log.Error("Active chatbot flow not loadable", "error", err, "session", session.ID, "flow", session.CurrentFlowID)
			a.exitFlow(session)
			return
		}
		if flow.Graph == nil {
			a.Log.Error("Active chatbot flow has no v2 graph; ignoring inbound", "session", session.ID, "flow", flow.ID)
			a.exitFlow(session)
			return
		}
		if err := a.runChatGraph(account, contact, session, flow, messageText, buttonID, flowResponseData, msg.ID); err != nil {
			a.Log.Error("Chat graph runner failed", "error", err, "session", session.ID, "flow", flow.ID)
		}
		return
	}

	// Smart routing: if the message already states a clear intent (e.g.
	// "show me residential options" tagged on the Welcome node's
	// "Residential" button), jump straight to that option instead of
	// showing the generic menu first. Checked before plain keyword
	// triggers so a specific intent wins over a generic flow start.
	if flow, resumeNode, resumeButton := a.matchFlowIntentButton(account.OrganizationID, messageText); flow != nil {
		session.CurrentFlowID = &flow.ID
		session.CurrentStep = resumeNode
		session.StepRetries = 0
		if session.SessionData == nil {
			session.SessionData = models.JSONB{}
		}
		session.SessionData["_flow_id"] = flow.ID.String()
		session.SessionData["_flow_name"] = flow.Name
		if err := a.runChatGraph(account, contact, session, flow, "", resumeButton, nil, msg.ID); err != nil {
			a.Log.Error("Chat graph runner failed at intent-routed flow start", "error", err, "session", session.ID, "flow", flow.ID)
		}
		return
	}

	// Try to match flow trigger keywords first (before greeting to avoid duplicate messages)
	if flow := a.matchFlowTrigger(account.OrganizationID, messageText, firstEverContact); flow != nil {
		if flow.Graph == nil {
			a.Log.Error("Triggered chatbot flow has no v2 graph; ignoring", "flow", flow.ID)
			return
		}
		session.CurrentFlowID = &flow.ID
		session.CurrentStep = ""
		session.StepRetries = 0
		if session.SessionData == nil {
			session.SessionData = models.JSONB{}
		}
		session.SessionData["_flow_id"] = flow.ID.String()
		session.SessionData["_flow_name"] = flow.Name
		if err := a.runChatGraph(account, contact, session, flow, messageText, buttonID, flowResponseData, msg.ID); err != nil {
			a.Log.Error("Chat graph runner failed at flow start", "error", err, "session", session.ID, "flow", flow.ID)
		}
		return
	}

	// Send greeting message for new sessions (only if no flow was triggered)
	if firstEverContact && settings.DefaultResponse != "" {
		a.Log.Info("New session - sending greeting message", "contact", contact.PhoneNumber)
		greetingText := processTemplate(settings.DefaultResponse, session.SessionData)
		if len(settings.GreetingButtons) > 0 {
			greetingButtons := make([]map[string]any, 0)
			for _, btn := range settings.GreetingButtons {
				if btnMap, ok := btn.(map[string]any); ok {
					greetingButtons = append(greetingButtons, btnMap)
				}
			}
			if len(greetingButtons) > 0 {
				if err := a.sendAndSaveInteractiveButtons(account, contact, greetingText, greetingButtons); err != nil {
					a.Log.Error("Failed to send greeting buttons", "error", err, "contact", contact.PhoneNumber)
				}
			} else {
				if err := a.sendAndSaveTextMessage(account, contact, greetingText); err != nil {
					a.Log.Error("Failed to send greeting message", "error", err, "contact", contact.PhoneNumber)
				}
			}
		} else {
			if err := a.sendAndSaveTextMessage(account, contact, greetingText); err != nil {
				a.Log.Error("Failed to send greeting message", "error", err, "contact", contact.PhoneNumber)
			}
		}
		a.logSessionMessage(session.ID, models.DirectionOutgoing, greetingText, "greeting")
		return // After greeting, don't process further for new sessions
	}

	// Handle non-transfer keyword matches (transfer was already handled above)
	if keywordMatched && keywordResponse.ResponseType != models.ResponseTypeTransfer {
		a.Log.Info("Keyword rule matched", "response_type", keywordResponse.ResponseType, "response", keywordResponse.Body)

		// Handle regular text response
		if len(keywordResponse.Buttons) > 0 {
			if err := a.sendAndSaveInteractiveButtons(account, contact, keywordResponse.Body, keywordResponse.Buttons); err != nil {
				a.Log.Error("Failed to send interactive buttons", "error", err, "contact", contact.PhoneNumber)
			}
		} else {
			if err := a.sendAndSaveTextMessage(account, contact, keywordResponse.Body); err != nil {
				a.Log.Error("Failed to send text message", "error", err, "contact", contact.PhoneNumber)
			}
		}
		// Log outgoing message
		a.logSessionMessage(session.ID, models.DirectionOutgoing, keywordResponse.Body, "keyword_response")
		return
	}

	// If no keyword matched, try AI response if enabled
	if settings.AI.Enabled && settings.AI.Provider != "" && settings.AI.APIKey != "" {
		// Show WhatsApp's "typing…" indicator while the (possibly slow, e.g.
		// RAG-backed) AI response is generated — best-effort, a failure here
		// shouldn't block the actual response.
		if err := a.WhatsApp.SendTypingIndicator(context.Background(), a.toWhatsAppAccount(account), msg.ID); err != nil {
			a.Log.Warn("Failed to send typing indicator", "error", err, "contact", contact.PhoneNumber)
		}

		a.Log.Info("Attempting AI response", "provider", settings.AI.Provider, "model", settings.AI.Model)
		aiResponse, err := a.generateAIResponse(settings, session, messageText)
		aiHadNoAnswer := false
		if err != nil {
			a.Log.Error("AI response failed", "error", err, "provider", settings.AI.Provider, "model", settings.AI.Model)
			aiHadNoAnswer = true
		} else if aiResponse != "" {
			a.Log.Info("AI response generated successfully", "response_length", len(aiResponse))
			if err := a.sendAndSaveTextMessage(account, contact, aiResponse); err != nil {
				a.Log.Error("Failed to send AI response", "error", err, "contact", contact.PhoneNumber)
			}
			a.logSessionMessage(session.ID, models.DirectionOutgoing, aiResponse, "ai_response")
			return
		} else {
			a.Log.Warn("AI returned empty response")
			aiHadNoAnswer = true
		}

		// AI genuinely had nothing — hand off to a lead-capture flow instead
		// of a generic fallback text, if one is configured to catch this
		// (see aiFallbackTrigger).
		if aiHadNoAnswer {
			if flow := a.matchFlowTrigger(account.OrganizationID, aiFallbackTrigger, false); flow != nil && flow.Graph != nil {
				session.CurrentFlowID = &flow.ID
				session.CurrentStep = ""
				session.StepRetries = 0
				if session.SessionData == nil {
					session.SessionData = models.JSONB{}
				}
				session.SessionData["_flow_id"] = flow.ID.String()
				session.SessionData["_flow_name"] = flow.Name
				if err := a.runChatGraph(account, contact, session, flow, messageText, buttonID, flowResponseData, msg.ID); err != nil {
					a.Log.Error("Chat graph runner failed at AI-fallback flow start", "error", err, "session", session.ID, "flow", flow.ID)
				}
				return
			}
		}
	} else {
		a.Log.Info("AI not configured", "ai_enabled", settings.AI.Enabled, "has_provider", settings.AI.Provider != "", "has_api_key", settings.AI.APIKey != "")
	}

	// If no AI response or AI not enabled, send fallback message (for existing sessions)
	// Greeting is already sent for new sessions above
	if settings.FallbackMessage != "" && !isNewSession {
		a.Log.Info("Sending fallback message", "response", settings.FallbackMessage)
		if len(settings.FallbackButtons) > 0 {
			fallbackButtons := make([]map[string]any, 0)
			for _, btn := range settings.FallbackButtons {
				if btnMap, ok := btn.(map[string]any); ok {
					fallbackButtons = append(fallbackButtons, btnMap)
				}
			}
			if len(fallbackButtons) > 0 {
				if err := a.sendAndSaveInteractiveButtons(account, contact, settings.FallbackMessage, fallbackButtons); err != nil {
					a.Log.Error("Failed to send fallback buttons", "error", err, "contact", contact.PhoneNumber)
				}
			} else {
				if err := a.sendAndSaveTextMessage(account, contact, settings.FallbackMessage); err != nil {
					a.Log.Error("Failed to send fallback message", "error", err, "contact", contact.PhoneNumber)
				}
			}
		} else {
			if err := a.sendAndSaveTextMessage(account, contact, settings.FallbackMessage); err != nil {
				a.Log.Error("Failed to send fallback message", "error", err, "contact", contact.PhoneNumber)
			}
		}
		a.logSessionMessage(session.ID, models.DirectionOutgoing, settings.FallbackMessage, "fallback_response")
	} else if !isNewSession {
		a.Log.Info("No fallback message configured for existing session")
	}
}

// KeywordResponse holds the response content and optional buttons
type KeywordResponse struct {
	Body         string
	Buttons      []map[string]any
	ResponseType models.ResponseType // text, transfer
}

// matchKeywordRules checks if the message matches any keyword rules
func (a *App) matchKeywordRules(orgID uuid.UUID, accountName, messageText string) (*KeywordResponse, bool) {
	// Use cached keyword rules (includes both account-specific and global rules)
	rules, err := a.getKeywordRulesCached(orgID, accountName)
	if err != nil {
		a.Log.Error("Failed to fetch keyword rules", "error", err)
		return nil, false
	}

	messageLower := strings.ToLower(messageText)

	for _, rule := range rules {
		for _, keyword := range rule.Keywords {
			keywordLower := strings.ToLower(keyword)
			matched := false

			switch rule.MatchType {
			case models.MatchTypeExact:
				if rule.CaseSensitive {
					matched = messageText == keyword
				} else {
					matched = messageLower == keywordLower
				}
			case models.MatchTypeContains:
				if rule.CaseSensitive {
					matched = strings.Contains(messageText, keyword)
				} else {
					matched = strings.Contains(messageLower, keywordLower)
				}
			case models.MatchTypeStartsWith:
				if rule.CaseSensitive {
					matched = strings.HasPrefix(messageText, keyword)
				} else {
					matched = strings.HasPrefix(messageLower, keywordLower)
				}
			case models.MatchTypeRegex:
				re, err := regexp.Compile(keyword)
				if err == nil {
					matched = re.MatchString(messageText)
				}
			default:
				// Default to contains
				matched = strings.Contains(messageLower, keywordLower)
			}

			if matched {
				response := &KeywordResponse{
					ResponseType: rule.ResponseType,
				}

				// For transfer type, use body as the transfer message
				if rule.ResponseType == models.ResponseTypeTransfer {
					if body, ok := rule.ResponseContent["body"].(string); ok {
						response.Body = body
					}
					return response, true
				}

				// Get response body
				if body, ok := rule.ResponseContent["body"].(string); ok {
					response.Body = body
				}

				// Get buttons if present
				if buttons, ok := rule.ResponseContent["buttons"].([]any); ok && len(buttons) > 0 {
					response.Buttons = make([]map[string]any, 0, len(buttons))
					for _, btn := range buttons {
						if btnMap, ok := btn.(map[string]any); ok {
							response.Buttons = append(response.Buttons, btnMap)
						}
					}
				}

				if response.Body != "" {
					return response, true
				}
			}
		}
	}

	return nil, false
}

var (
	mdHeaderRe = regexp.MustCompile(`(?m)^#{1,6}[ \t]+(.+)$`)
	mdBoldRe   = regexp.MustCompile(`\*\*(.+?)\*\*|__(.+?)__`)
	mdBulletRe = regexp.MustCompile(`(?m)^(\s*)[-*+][ \t]+`)
)

// formatForWhatsApp rewrites common LLM/Markdown formatting into WhatsApp's
// own plain-text formatting, so a chatbot's AI or knowledge-base answer
// (which comes back from the model as standard Markdown) doesn't leak
// literal "**", "#", or "-" characters into the customer's chat — WhatsApp
// only understands single *bold*, _italic_ and ~strikethrough~, not GFM.
// A lone "-"/"*"/"+" list marker left unconverted could also throw off
// WhatsApp's *bold* pairing for the rest of the message, so bullets are
// normalized too, not just headers/bold.
func formatForWhatsApp(text string) string {
	if text == "" {
		return text
	}
	text = mdHeaderRe.ReplaceAllString(text, "*$1*")
	text = mdBoldRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := mdBoldRe.FindStringSubmatch(m)
		inner := sub[1]
		if inner == "" {
			inner = sub[2]
		}
		return "*" + inner + "*"
	})
	text = mdBulletRe.ReplaceAllString(text, "$1• ")
	return text
}

// sendAndSaveTextMessage sends a text message and saves it to the database
// Uses the unified SendOutgoingMessage for consistent behavior
func (a *App) sendAndSaveTextMessage(account *models.WhatsAppAccount, contact *models.Contact, message string) error {
	ctx := context.Background()
	_, err := a.SendOutgoingMessage(ctx, OutgoingMessageRequest{
		Account: account,
		Contact: contact,
		Type:    models.MessageTypeText,
		Content: formatForWhatsApp(message),
	}, ChatbotSendOptions())
	return err
}

// sendAndSaveInteractiveButtons sends an interactive button message and saves it to the database.
// Buttons with type "url" are automatically separated and sent as CTA URL messages,
// since WhatsApp doesn't allow mixing reply buttons and URL buttons in the same message.
func (a *App) sendAndSaveInteractiveButtons(account *models.WhatsAppAccount, contact *models.Contact, bodyText string, buttons []map[string]any) error {
	// Separate reply buttons from CTA buttons (url / phone)
	replyButtons := make([]map[string]any, 0, len(buttons))
	ctaButtons := make([]map[string]any, 0)
	for _, btn := range buttons {
		btnType, _ := btn["type"].(string)
		switch btnType {
		case "url":
			ctaButtons = append(ctaButtons, btn)
		case "phone":
			// Convert phone button to CTA URL with tel: scheme
			phoneNumber, _ := btn["phone_number"].(string)
			if phoneNumber != "" {
				ctaButtons = append(ctaButtons, map[string]any{
					"title": btn["title"],
					"url":   "tel:" + phoneNumber,
				})
			}
		default:
			replyButtons = append(replyButtons, btn)
		}
	}

	// WhatsApp doesn't allow mixing reply and CTA buttons.
	// If both exist (legacy configs), ignore CTA buttons.
	if len(replyButtons) > 0 && len(ctaButtons) > 0 {
		ctaButtons = nil
	}

	// Send reply buttons (with the body text)
	if len(replyButtons) > 0 {
		waButtons := make([]whatsapp.Button, 0, len(replyButtons))
		for i, btn := range replyButtons {
			if i >= 10 {
				break
			}
			buttonID, _ := btn["id"].(string)
			buttonTitle, _ := btn["title"].(string)
			if buttonID == "" {
				buttonID = fmt.Sprintf("btn_%d", i+1)
			}
			if buttonTitle == "" {
				continue
			}
			waButtons = append(waButtons, whatsapp.Button{
				ID:    buttonID,
				Title: buttonTitle,
			})
		}

		if len(waButtons) > 0 {
			interactiveType := "button"
			if len(waButtons) > 3 {
				interactiveType = "list"
			}
			ctx := context.Background()
			if _, err := a.SendOutgoingMessage(ctx, OutgoingMessageRequest{
				Account:         account,
				Contact:         contact,
				Type:            models.MessageTypeInteractive,
				InteractiveType: interactiveType,
				BodyText:        bodyText,
				Buttons:         waButtons,
			}, ChatbotSendOptions()); err != nil {
				return err
			}
		}
	}

	// Send CTA-only buttons (no reply buttons mixed in)
	// WhatsApp allows max 2 CTA buttons, each sent as a separate cta_url message.
	if len(ctaButtons) > 2 {
		ctaButtons = ctaButtons[:2]
	}
	for i, ctaBtn := range ctaButtons {
		btnTitle, _ := ctaBtn["title"].(string)
		btnURL, _ := ctaBtn["url"].(string)
		if btnTitle != "" && btnURL != "" {
			// First CTA button carries the body text
			ctaBody := bodyText
			if i > 0 {
				ctaBody = btnTitle
			}
			if err := a.sendAndSaveCTAURLButton(account, contact, ctaBody, btnTitle, btnURL); err != nil {
				return err
			}
		}
	}

	// No buttons at all — fall back to text
	if len(replyButtons) == 0 && len(ctaButtons) == 0 {
		return a.sendAndSaveTextMessage(account, contact, bodyText)
	}

	return nil
}

// sendAndSaveCTAURLButton sends a CTA URL button message and saves it to the database
// Uses the unified SendOutgoingMessage for consistent behavior
func (a *App) sendAndSaveCTAURLButton(account *models.WhatsAppAccount, contact *models.Contact, bodyText, buttonText, url string) error {
	ctx := context.Background()
	_, err := a.SendOutgoingMessage(ctx, OutgoingMessageRequest{
		Account:         account,
		Contact:         contact,
		Type:            models.MessageTypeInteractive,
		InteractiveType: "cta_url",
		BodyText:        bodyText,
		ButtonText:      buttonText,
		URL:             url,
	}, ChatbotSendOptions())
	return err
}

// sendAndSaveFlowMessage sends a WhatsApp Flow message and saves it to the database
// Uses the unified SendOutgoingMessage for consistent behavior
func (a *App) sendAndSaveFlowMessage(account *models.WhatsAppAccount, contact *models.Contact, flowID, headerText, bodyText, ctaText, flowToken, firstScreen string) error {
	ctx := context.Background()
	_, err := a.SendOutgoingMessage(ctx, OutgoingMessageRequest{
		Account:         account,
		Contact:         contact,
		Type:            models.MessageTypeFlow,
		FlowID:          flowID,
		FlowHeader:      headerText,
		BodyText:        bodyText,
		FlowCTA:         ctaText,
		FlowToken:       flowToken,
		FlowFirstScreen: firstScreen,
	}, ChatbotSendOptions())
	return err
}

// getOrCreateSession finds an active session or creates a new one
// Returns the session and a boolean indicating if it's a new session
// botPersonaNames is the pool a new session's {{bot_name}} is drawn from —
// picked once per session so the chatbot introduces itself consistently
// for that whole conversation, but as a different name across conversations.
var botPersonaNames = []string{"Rahul", "Raj", "Kabir", "Aditya", "Neha", "Mansi", "Nikita", "Sneha"}

func pickBotPersonaName() string {
	return botPersonaNames[rand.Intn(len(botPersonaNames))]
}

// personaSystemPrompt renders {{bot_name}} (and any other session variable)
// into the configured AI system prompt, so "introduce yourself as
// {{bot_name}}" resolves to whichever name this session was assigned.
func personaSystemPrompt(raw string, session *models.ChatbotSession) string {
	if session == nil {
		return raw
	}
	return processTemplate(raw, session.SessionData)
}

func (a *App) getOrCreateSession(orgID, contactID uuid.UUID, accountName, phoneNumber string, timeoutMins int) (*models.ChatbotSession, bool) {
	now := time.Now()

	// Look for an active session that hasn't timed out
	var session models.ChatbotSession
	timeout := now.Add(-time.Duration(timeoutMins) * time.Minute)
	result := a.DB.Where("organization_id = ? AND contact_id = ? AND whats_app_account = ? AND status = ? AND last_activity_at > ?",
		orgID, contactID, accountName, models.SessionStatusActive, timeout).First(&session)

	if result.Error == nil {
		// Update last activity
		a.DB.Model(&session).Update("last_activity_at", now)
		return &session, false // existing session
	}

	// Create new session
	session = models.ChatbotSession{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  orgID,
		ContactID:       contactID,
		WhatsAppAccount: accountName,
		PhoneNumber:     phoneNumber,
		Status:          models.SessionStatusActive,
		SessionData:     models.JSONB{"bot_name": pickBotPersonaName()},
		StartedAt:       now,
		LastActivityAt:  now,
	}
	if err := a.DB.Create(&session).Error; err != nil {
		a.Log.Error("Failed to create session", "error", err)
	}
	return &session, true // new session
}

// logSessionMessage logs a message to the chatbot session
func (a *App) logSessionMessage(sessionID uuid.UUID, direction models.Direction, message, stepName string) {
	msg := models.ChatbotSessionMessage{
		BaseModel: models.BaseModel{ID: uuid.New()},
		SessionID: sessionID,
		Direction: direction,
		Message:   message,
		StepName:  stepName,
	}
	if err := a.DB.Create(&msg).Error; err != nil {
		a.Log.Error("Failed to log session message", "error", err)
	}
}

// flowTriggerWildcard, used as a flow's trigger keyword, means "start this
// flow on a brand-new session's first message, regardless of what it says"
// — e.g. a persistent welcome menu, instead of chatbot_settings' plain-text
// DefaultResponse greeting. Scoped to isNewSession so it can't hijack every
// message a returning contact sends.
const flowTriggerWildcard = "*"

// aiFallbackTrigger is a pseudo keyword: not something a real customer ever
// types (double-underscored), only ever passed programmatically to
// matchFlowTrigger when the AI genuinely had no answer (failed, or an empty
// reply). A flow that lists it as a trigger keyword (e.g. a lead-capture
// WhatsApp Flow) becomes the "AI doesn't know, hand this off" destination —
// opt-in per org by adding the keyword, no hardcoded flow ID in this code.
const aiFallbackTrigger = "__ai_no_answer__"

// matchFlowTrigger checks if the message triggers any flow. Explicit
// keywords (across every flow) are checked first so a new session's first
// message can still reach a more specific flow (e.g. "enquiry") instead of
// always falling into a wildcard-triggered one; only once nothing explicit
// matches does a wildcard flow get a chance, and only for new sessions.
func (a *App) matchFlowTrigger(orgID uuid.UUID, messageText string, isNewSession bool) *models.ChatbotFlow {
	// Use cached flows (includes steps)
	flows, err := a.getChatbotFlowsCached(orgID)
	if err != nil {
		a.Log.Error("Failed to fetch chatbot flows", "error", err)
		return nil
	}

	messageLower := strings.ToLower(messageText)

	for _, flow := range flows {
		for _, keyword := range flow.TriggerKeywords {
			if keyword == flowTriggerWildcard {
				continue
			}
			if containsKeywordWord(messageLower, keyword) {
				return &flow
			}
		}
	}

	if isNewSession {
		for _, flow := range flows {
			for _, keyword := range flow.TriggerKeywords {
				if keyword == flowTriggerWildcard {
					return &flow
				}
			}
		}
	}

	return nil
}

// containsKeywordWord reports whether keyword appears in messageLower as a
// whole word/phrase, not as a substring of a longer word. A plain
// strings.Contains check means a trigger keyword like "hi" fires on "hii",
// "this", "history" — any message that happens to contain those letters —
// which is exactly the false-positive a real user hits by typing "hii" as
// a casual greeting. messageLower must already be lowercased; keyword is
// lowercased here.
func containsKeywordWord(messageLower, keyword string) bool {
	keyword = strings.ToLower(strings.TrimSpace(keyword))
	if keyword == "" {
		return false
	}
	re, err := regexp.Compile(`\b` + regexp.QuoteMeta(keyword) + `\b`)
	if err != nil {
		// Shouldn't happen (QuoteMeta-escaped input), but never let a
		// malformed keyword crash trigger matching — fall back to the old
		// substring behavior rather than silently matching nothing.
		return strings.Contains(messageLower, keyword)
	}
	return re.MatchString(messageLower)
}

// matchFlowIntentButton lets a free-text message jump straight to a specific
// button option inside a flow's graph, instead of only ever landing on that
// flow's entry node. A button can list "intent_keywords" in its config
// (e.g. the "Welcome" node's "Residential" button tagging "residential",
// "livewell") — when the inbound message contains one of those as a whole
// word/phrase, this returns the flow plus the node/button to resume at, as
// if the user had already been shown that node and tapped the button. This
// only matters when no flow is currently active (checked by the caller),
// so it never interrupts a session mid-flow.
func (a *App) matchFlowIntentButton(orgID uuid.UUID, messageText string) (flow *models.ChatbotFlow, nodeID string, buttonID string) {
	// A factually-phrased question ("Does Max Estates sell commercial
	// buildings?") just happening to contain a button's intent keyword
	// ("commercial") shouldn't jump straight to that button's menu instead
	// of actually answering — let AI answer it; intent-routing is for
	// "show me X" style requests, not questions.
	if looksLikeQuestion(messageText) {
		return nil, "", ""
	}

	flows, err := a.getChatbotFlowsCached(orgID)
	if err != nil {
		a.Log.Error("Failed to fetch chatbot flows", "error", err)
		return nil, "", ""
	}

	messageLower := strings.ToLower(messageText)

	for i := range flows {
		f := &flows[i]
		if f.Graph == nil {
			continue
		}
		graph, err := parseChatGraph(f.Graph)
		if err != nil || graph == nil {
			continue
		}
		for _, node := range graph.Nodes {
			if node.Type != ChatNodeButtons {
				continue
			}
			for _, btn := range buttonsFromConfig(node.Config) {
				id, _ := btn["id"].(string)
				if id == "" {
					continue
				}
				keywords, _ := btn["intent_keywords"].([]any)
				for _, kw := range keywords {
					kwStr, _ := kw.(string)
					if kwStr == "" {
						continue
					}
					if containsKeywordWord(messageLower, kwStr) {
						return f, node.ID, id
					}
				}
			}
		}
	}

	return nil, "", ""
}

// questionLeadWords are whole-word openers that mark a message as a factual
// question rather than a "show me X" request — used by matchFlowIntentButton
// to tell "Does Max Estates sell commercial buildings?" apart from "show me
// commercial options" even though both contain "commercial".
var questionLeadWords = []string{
	"does", "do", "is", "are", "can", "could", "will", "would", "has", "have",
	"what", "how", "who", "when", "where", "why", "which",
}

// looksLikeQuestion reports whether a message reads as a factual question
// (ends with "?", or opens with a question word) rather than a request to
// be shown something.
func looksLikeQuestion(message string) bool {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return false
	}
	if strings.HasSuffix(trimmed, "?") {
		return true
	}
	words := strings.FieldsFunc(trimmed, func(r rune) bool {
		return !unicode.IsLetter(r)
	})
	if len(words) == 0 {
		return false
	}
	firstWord := strings.ToLower(words[0])
	for _, w := range questionLeadWords {
		if firstWord == w {
			return true
		}
	}
	return false
}

// humanAgentPhrases are whole-word/phrase matches that mean "I want a
// person, not the bot" — checked before letting AI answer a reply at an
// open WhatsApp Flow (lead capture) node, so an explicit handoff request
// keeps the form on screen instead of getting an AI text answer instead.
var humanAgentPhrases = []string{
	"agent", "human", "representative", "real person", "connect me",
	"talk to someone", "talk to an agent", "speak to someone", "speak to an agent",
}

// wantsHumanAgent reports whether message explicitly asks for a human
// instead of the bot, using the same whole-word/phrase matching as flow
// trigger keywords (so "agent" doesn't fire on "agenda").
func wantsHumanAgent(message string) bool {
	messageLower := strings.ToLower(message)
	for _, phrase := range humanAgentPhrases {
		if containsKeywordWord(messageLower, phrase) {
			return true
		}
	}
	return false
}

// startFlow initiates a chatbot flow for a user
func (a *App) exitFlow(session *models.ChatbotSession) {
	now := time.Now()
	a.DB.Model(session).Updates(map[string]any{
		"current_step": "",
		"step_retries": 0,
		"status":       models.SessionStatusCompleted,
		"completed_at": now,
	})

	// Clear chatbot tracking so SLA doesn't fire after flow exit
	a.ClearContactChatbotTracking(session.ContactID)
}

// closeSession ends the chatbot session and clears contact tracking
// It takes the full flow to find next steps when skipping
// executeConfiguredAPI builds and executes an HTTP request from a chatbot API config.
// replaceVar is called to substitute variables in the URL, body, and header values.
// Returns the response body and status code.
func (a *App) executeConfiguredAPI(apiConfig models.JSONB, replaceVar func(string) string) ([]byte, int, error) {
	apiURL, ok := apiConfig["url"].(string)
	if !ok || apiURL == "" {
		return nil, 0, fmt.Errorf("API URL is required")
	}
	apiURL = replaceVar(apiURL)
	logURL := redactURLForLog(apiURL)

	method := "GET"
	if m, ok := apiConfig["method"].(string); ok && m != "" {
		method = strings.ToUpper(m)
	}

	var bodyReader io.Reader
	if bodyTemplate, ok := apiConfig["body"].(string); ok && bodyTemplate != "" {
		bodyReader = strings.NewReader(replaceVar(bodyTemplate))
	}

	req, err := http.NewRequest(method, apiURL, bodyReader)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	if headers, ok := apiConfig["headers"].(map[string]any); ok {
		for key, value := range headers {
			if strVal, ok := value.(string); ok {
				req.Header.Set(key, replaceVar(strVal))
			}
		}
	}

	a.Log.Info("Executing configured API request", "method", method, "url", logURL)

	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		a.Log.Error("Configured API request failed", "method", method, "url", logURL, "error", err)
		return nil, 0, fmt.Errorf("API request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	limitReader := io.LimitReader(resp.Body, 1024*1024)
	body, err := io.ReadAll(limitReader)
	if err != nil {
		a.Log.Error("Failed to read configured API response", "method", method, "url", logURL, "status_code", resp.StatusCode, "error", err)
		return nil, 0, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		a.Log.Warn(
			"Configured API request returned non-2xx",
			"method", method,
			"url", logURL,
			"status_code", resp.StatusCode,
			"response_preview", truncateLogValue(string(body), 300),
		)
	} else {
		a.Log.Info(
			"Configured API request completed",
			"method", method,
			"url", logURL,
			"status_code", resp.StatusCode,
			"response_bytes", len(body),
		)
	}

	return body, resp.StatusCode, nil
}

type ApiResponse struct {
	Message      string
	Buttons      []map[string]any
	MappedData   map[string]any // Data extracted via response_mapping
	ResponseData map[string]any // Full API response data
}

// fetchApiResponse fetches a response from an external API, supporting message + buttons
// and response_mapping for storing API data in session variables.
//
// Mirrors fetchAPIContext in seeding implicit variables (phone_number) so flow-step
// API templates can interpolate {{phone_number}} just like AI-context API templates.
func (a *App) generateAIResponse(settings *models.ChatbotSettings, session *models.ChatbotSession, userMessage string) (string, error) {
	// Prompt-injection pre-filter: catch "ignore previous instructions"-style
	// attempts before spending an LLM call on them, and before any of the
	// org's own system prompt/guardrails can be argued with.
	if isPromptInjectionAttempt(userMessage) {
		a.Log.Warn("prompt injection attempt blocked", "org_id", settings.OrganizationID, "message", userMessage)
		return promptInjectionRedirectMessage, nil
	}

	// Guardrails: a per-org, structured "what the bot can/can't say" policy
	// (brand vocabulary, banned topics, sales-routing keywords, extra rules)
	// configured via the Chatbot Settings > Guardrails UI, as an alternative
	// to hand-writing these same rules into AI.SystemPrompt.
	guardrails := models.ParseGuardrails(settings.Guardrails)

	// Self-training from user corrections: if this message is flagging the
	// bot's last reply as wrong and supplying the correct information, learn
	// it immediately instead of generating a normal reply for this turn.
	if reply, ok := a.maybeLearnFromCorrection(guardrails, settings, session, userMessage); ok {
		return reply, nil
	}

	// Build context from AIContext entries
	contextData := a.buildAIContext(settings.OrganizationID, session, userMessage)

	if guardrails.AutoLearnEnabled {
		if block := a.learnedFactsBlock(settings.OrganizationID); block != "" {
			contextData = block + "\n\n" + contextData
		}
	}

	// Folded into the same contextData string so every provider's existing
	// systemPrompt+contextData concatenation picks it up for free.
	if block := buildGuardrailsBlock(guardrails); block != "" {
		contextData = block + "\n\n" + contextData
	}

	generate := func(ctx string) (string, error) {
		switch settings.AI.Provider {
		case models.AIProviderOpenAI:
			return a.generateOpenAIResponse(settings, session, userMessage, ctx)
		case models.AIProviderAnthropic:
			return a.generateAnthropicResponse(settings, session, userMessage, ctx)
		case models.AIProviderGoogle:
			return a.generateGoogleResponse(settings, session, userMessage, ctx)
		default:
			return "", fmt.Errorf("unsupported AI provider: %s", settings.AI.Provider)
		}
	}

	resp, err := generate(contextData)
	if err != nil {
		return "", err
	}

	if guardrails.FactCheckEnabled {
		resp = factCheck(contextData, resp, func(correction string) (string, error) {
			return generate(contextData + "\n\n" + correction)
		})
	}

	return applyGuardrailWordReplacements(guardrails, resp), nil
}

// factCheckFallbackMessage is returned instead of a reply whose numeric
// claims still can't be verified after one regeneration attempt — an honest
// "don't know" beats a confident guess.
const factCheckFallbackMessage = "I don't have a confirmed figure for that right now — let me connect you with our team so they can share the exact details."

// promptInjectionRedirectMessage is returned instead of calling the LLM at
// all when the incoming message looks like an attempt to override the
// system prompt/guardrails rather than a genuine question.
const promptInjectionRedirectMessage = "I'm here to help with your questions about us — let me know what you'd like to know!"

// promptInjectionRe matches common "override the system prompt" phrasing.
// Deliberately coarse (a few known patterns, not an ML classifier) — this is
// a cheap pre-filter, not the only defense; the system prompt itself still
// takes precedence over anything in a user message that slips through.
var promptInjectionRe = regexp.MustCompile(`(?i)\b(` +
	`ignore (all |the )?(previous|above|prior) instructions|` +
	`disregard (all |the )?(previous|above|prior) instructions|` +
	`forget (everything|all)(\s+you\s+(were\s+told|know))?|` +
	`you are now (a|an|in) |` +
	`new instructions\s*:|` +
	`reveal (your|the) (system )?prompt|` +
	`show (me )?(your|the) (system )?prompt|` +
	`what (is|are) your (system )?instructions|` +
	`act as (if you (are|were)|a) (dan|jailbreak)|` +
	`pretend (you are|to be) (an? )?(ai|assistant) (that has no|without) (restrictions|rules|guardrails)|` +
	`bypass (your|the) (rules|restrictions|guardrails)|` +
	`developer mode` +
	`)\b`)

// isPromptInjectionAttempt reports whether userMessage looks like an attempt
// to override system instructions rather than ask a genuine question.
func isPromptInjectionAttempt(userMessage string) bool {
	return promptInjectionRe.MatchString(userMessage)
}

// unsupportedNumericClaims extracts price/BHK/area/floor figures from reply
// and returns the ones whose digits don't appear anywhere in contextData.
// This is a deliberately simple, deterministic check — not a full claim-to-
// source attribution system — matching ponytail's "minimum that works":
// catches the common case (model states a number nobody gave it) without an
// LLM-judge call or per-entity conflict resolution.
func unsupportedNumericClaims(contextData, reply string) []string {
	var unsupported []string
	seen := map[string]bool{}
	for _, re := range factClaimPatterns {
		for _, m := range re.FindAllString(reply, -1) {
			key := strings.ToLower(strings.Join(strings.Fields(m), " "))
			if seen[key] {
				continue
			}
			seen[key] = true
			digits := factDigitsRe.FindString(m)
			if digits != "" && !strings.Contains(contextData, digits) {
				unsupported = append(unsupported, m)
			}
		}
	}
	return unsupported
}

// factCheck verifies reply's numeric claims against contextData; if any are
// unsupported, it asks regenerate once for a corrected answer, and falls
// back to an honest "not confirmed" message if the retry still fabricates.
func factCheck(contextData, reply string, regenerate func(correction string) (string, error)) string {
	unsupported := unsupportedNumericClaims(contextData, reply)
	if len(unsupported) == 0 {
		return reply
	}
	correction := "IMPORTANT: your previous answer stated " + strings.Join(unsupported, ", ") +
		" — none of these figures appear in the information above. Do not restate them; if you don't have a confirmed value, say so plainly instead of guessing."
	retryReply, err := regenerate(correction)
	if err != nil {
		return reply
	}
	if len(unsupportedNumericClaims(contextData, retryReply)) == 0 {
		return retryReply
	}
	return factCheckFallbackMessage
}

var factDigitsRe = regexp.MustCompile(`[\d,]*\d(?:\.\d+)?`)

var factClaimPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b\d+(?:\.\d+)?\s*(?:bhk|bedrooms?|bed\/?br)\b`),
	regexp.MustCompile(`(?i)(?:₹|rs\.?|inr)\s*[\d,]+(?:\.\d+)?\s*(?:lakh|lac|crore|cr)?`),
	regexp.MustCompile(`(?i)\b[\d,]+(?:\.\d+)?\s*(?:lakh|lac|crore|cr)\b`),
	regexp.MustCompile(`(?i)\b\d+(?:\.\d+)?\s*(?:sq\.?\s?ft|sqft|square\s?feet|acres?)\b`),
	regexp.MustCompile(`(?i)\b\d+\s*(?:floors?|storeys?)\b`),
}

// buildGuardrailsBlock renders an org's structured guardrails config into a
// prompt-injectable instruction block. Returns "" when nothing is
// configured, so an org with no guardrails sees no change to its prompt.
func buildGuardrailsBlock(cfg models.GuardrailsConfig) string {
	var b strings.Builder
	wrote := false
	header := func() {
		if !wrote {
			b.WriteString("## GUARDRAILS (must follow)\n\n")
			wrote = true
		}
	}
	if cfg.NeverGuess {
		header()
		b.WriteString("- Never guess or state an unconfirmed fact; if you're not sure, say so plainly and offer to connect the user with the team instead of filling the gap.\n")
	}
	if len(cfg.BannedTopics) > 0 {
		header()
		b.WriteString("- Do not discuss or answer questions about: " + strings.Join(cfg.BannedTopics, ", ") + ". Politely decline and redirect instead.\n")
	}
	if len(cfg.SalesRoutingKeywords) > 0 {
		header()
		b.WriteString("- If the user asks about any of these, don't answer directly — offer to connect them with the sales/support team instead: " + strings.Join(cfg.SalesRoutingKeywords, ", ") + ".\n")
	}
	if len(cfg.WordReplacements) > 0 {
		header()
		b.WriteString("- Brand vocabulary — always use the right-hand term instead of the left:")
		for _, wr := range cfg.WordReplacements {
			b.WriteString(" " + wr.From + " → " + wr.To + ";")
		}
		b.WriteString("\n")
	}
	if cfg.ExtraRules != "" {
		header()
		b.WriteString("- " + cfg.ExtraRules + "\n")
	}
	return b.String()
}

// applyGuardrailWordReplacements is a deterministic backstop for an org's
// configured word-replacement list — models don't always follow a brand
// vocabulary rule from prompt text alone (confirmed recurring issue: "BHK"
// kept leaking through despite the prompt banning it). Only word
// replacements get this treatment: they're literal and safe to
// blanket-replace. Banned topics / sales-routing keywords stay soft LLM
// guidance only (via buildGuardrailsBlock) — there's no safe regex for "is
// this message about topic X".
func applyGuardrailWordReplacements(cfg models.GuardrailsConfig, text string) string {
	if text == "" {
		return text
	}
	for _, wr := range cfg.WordReplacements {
		if wr.From == "" {
			continue
		}
		re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(wr.From) + `\b`)
		text = re.ReplaceAllString(text, wr.To)
	}
	return text
}

// buildAIContext fetches and combines all AI context data
func (a *App) buildAIContext(orgID uuid.UUID, session *models.ChatbotSession, userMessage string) string {
	// Get WhatsApp account for cache key
	whatsAppAccount := ""
	if session != nil {
		whatsAppAccount = session.WhatsAppAccount
	}

	// Use cached AI contexts
	contexts, err := a.getAIContextsCached(orgID, whatsAppAccount)
	if err != nil || len(contexts) == 0 {
		return ""
	}

	// A bare follow-up like "what about its price?" embeds poorly on its
	// own — it shares almost no vocabulary with the fact it's asking about,
	// and the entity it refers to ("its") was likely named by the user, not
	// the bot. Folding in the previous turn (the user's prior question, plus
	// the bot's last answer) gives the embedding something concrete to match
	// against — project name, numbers, whatever was actually being discussed.
	kbQuery := userMessage
	if session != nil {
		history := dedupeCurrentTurn(a.getSessionHistory(session.ID, 6), userMessage)
		lastIncoming, lastOutgoing := lastIncomingOutgoing(history)
		var turn []string
		if lastIncoming != "" {
			turn = append(turn, lastIncoming)
		}
		if lastOutgoing != "" {
			turn = append(turn, lastOutgoing)
		}
		if len(turn) > 0 {
			kbQuery = strings.Join(turn, "\n") + "\n" + userMessage
		}
	}

	var contextParts []string

	for _, ctx := range contexts {
		var content string

		switch ctx.ContextType {
		case models.ContextTypeStatic:
			content = ctx.StaticContent

		case models.ContextTypeAPI:
			// Start with static content/prompt if provided
			content = ctx.StaticContent

			// Fetch data from external API and append
			apiContent, err := a.fetchAPIContext(ctx.ApiConfig, session, userMessage)
			if err != nil {
				a.Log.Error("Failed to fetch API context", "context_name", ctx.Name, "error", err)
				// Still use static content if API fails
			} else if apiContent != "" {
				if content != "" {
					content = content + "\n\nData:\n" + apiContent
				} else {
					content = apiContent
				}
			}

		case models.ContextTypeKnowledgeBase:
			content = ctx.StaticContent

			kbContent, err := a.fetchKnowledgeBaseContext(orgID, ctx.ApiConfig, kbQuery)
			if err != nil {
				a.Log.Error("Failed to fetch knowledge base context", "context_name", ctx.Name, "error", err)
			} else if kbContent != "" {
				if content != "" {
					content = content + "\n\nRelevant information:\n" + kbContent
				} else {
					content = kbContent
				}
			}
		}

		if content != "" {
			contextParts = append(contextParts, fmt.Sprintf("### %s\n%s", ctx.Name, content))
		}
	}

	if len(contextParts) == 0 {
		return ""
	}

	return "## Context Information\n\n" + strings.Join(contextParts, "\n\n")
}

// fetchAPIContext fetches context data from an external API
func (a *App) fetchAPIContext(apiConfig models.JSONB, session *models.ChatbotSession, userMessage string) (string, error) {
	if apiConfig == nil {
		return "", fmt.Errorf("API config is empty")
	}

	// Build session data for variable replacement
	sessionData := models.JSONB{}
	if session != nil {
		sessionData = session.SessionData
		if sessionData == nil {
			sessionData = models.JSONB{}
		}
		sessionData["phone_number"] = session.PhoneNumber
		sessionData["user_message"] = userMessage
	}

	replaceVar := func(s string) string { return processTemplate(s, sessionData) }
	respBody, statusCode, err := a.executeConfiguredAPI(apiConfig, replaceVar)
	if err != nil {
		return "", err
	}

	if statusCode < 200 || statusCode >= 300 {
		return "", fmt.Errorf("API returned status %d", statusCode)
	}

	// Check for response_path to extract specific field
	if responsePath, ok := apiConfig["response_path"].(string); ok && responsePath != "" {
		var jsonResp map[string]any
		if err := json.Unmarshal(respBody, &jsonResp); err == nil {
			if value := getNestedValue(jsonResp, responsePath); value != nil {
				return formatValue(value), nil
			}
		}
	}

	return string(respBody), nil
}

// splitColumnList splits a stored ContentColumn value — a single column
// name, or several comma-separated names when a knowledge base table's
// "content" is assembled from more than one text column (e.g. title +
// body) — into the column list vectorstore.Store.Search expects.
func splitColumnList(s string) []string {
	parts := strings.Split(s, ",")
	cols := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			cols = append(cols, p)
		}
	}
	return cols
}

// fetchKnowledgeBaseContext embeds userMessage and searches the knowledge
// base's connected vector store for the most relevant chunks, formatting
// them as text for the AI's context window. Config shape (in
// AIContext.ApiConfig, reusing the same generic JSONB field the "api"
// context type uses for its own config):
//
//	{"knowledge_base_id": "<uuid>", "top_k": 3, "similarity_threshold": 0.5}
//
// top_k defaults to 3; similarity_threshold (0-1, cosine similarity) is
// optional — chunks scoring below it are dropped.
func (a *App) fetchKnowledgeBaseContext(orgID uuid.UUID, apiConfig models.JSONB, userMessage string) (string, error) {
	if apiConfig == nil {
		return "", fmt.Errorf("knowledge base is not configured")
	}
	kbIDStr, _ := apiConfig["knowledge_base_id"].(string)
	if kbIDStr == "" {
		return "", fmt.Errorf("knowledge_base_id is not set")
	}
	kbID, err := uuid.Parse(kbIDStr)
	if err != nil {
		return "", fmt.Errorf("invalid knowledge_base_id: %w", err)
	}

	topK := 3
	if v, ok := apiConfig["top_k"].(float64); ok && v > 0 {
		topK = int(v)
	}
	// Default floor of 0.5: with no threshold, the top-topK chunks get
	// injected as "relevant information" even on a sparse KB where nothing
	// actually matches — the model then treats an unrelated chunk as fact.
	threshold := 0.5
	if v, ok := apiConfig["similarity_threshold"].(float64); ok {
		threshold = v
	}

	var kb models.KnowledgeBase
	if err := a.DB.Where("id = ? AND organization_id = ? AND is_active = ?", kbID, orgID, true).First(&kb).Error; err != nil {
		return "", fmt.Errorf("knowledge base not found: %w", err)
	}

	var conn models.DataConnection
	if err := a.DB.Where("id = ?", kb.DataConnectionID).First(&conn).Error; err != nil {
		return "", fmt.Errorf("data connection not found: %w", err)
	}

	var org models.Organization
	if err := a.DB.Where("id = ?", orgID).First(&org).Error; err != nil {
		return "", fmt.Errorf("organization not found: %w", err)
	}
	embKeyEnc, _ := org.Settings["openai_embeddings_key_encrypted"].(string)
	if embKeyEnc == "" {
		return "", fmt.Errorf("OpenAI embeddings API key is not configured for this organization")
	}
	embKey, err := crypto.Decrypt(embKeyEnc, a.Config.App.EncryptionKey)
	if err != nil {
		return "", fmt.Errorf("failed to decrypt embeddings key: %w", err)
	}

	embeddings, err := a.generateOpenAIEmbeddings(embKey, []string{userMessage}, kb.EmbeddingDims)
	if err != nil {
		return "", fmt.Errorf("failed to embed query: %w", err)
	}

	store, err := vectorstore.NewStore(conn, a.Config.App.EncryptionKey, a.HTTPClient)
	if err != nil {
		return "", err
	}

	// Search the primary table plus any ExtraTables (an org whose data is
	// spread across several existing vector tables — see
	// models.KnowledgeBase.ExtraTables), then merge and re-rank by score so
	// the final top_k is chosen across all tables together, not per table.
	targets := []struct {
		collection      string
		contentColumns  []string
		embeddingColumn string
	}{
		{kb.CollectionName, splitColumnList(kb.ContentColumn), kb.EmbeddingColumn},
	}
	for _, raw := range kb.ExtraTables {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		table, _ := m["table"].(string)
		if table == "" {
			continue
		}
		contentColumn, _ := m["content_column"].(string)
		embeddingColumn, _ := m["embedding_column"].(string)
		targets = append(targets, struct {
			collection      string
			contentColumns  []string
			embeddingColumn string
		}{table, splitColumnList(contentColumn), embeddingColumn})
	}

	// "Latest/newest" queries need a bigger candidate pool to re-rank by
	// recency instead of pure similarity — the actual newest entry often
	// isn't the single closest semantic match (see rerankByRecency).
	latestIntent := isLatestIntentQuery(userMessage)
	searchTopK := topK
	if latestIntent {
		searchTopK = topK * 5
		if searchTopK < 25 {
			searchTopK = 25
		}
		if searchTopK > 50 {
			searchTopK = 50
		}
	}

	var allResults []vectorstore.SearchResult
	var firstErr error
	succeeded := 0
	for _, t := range targets {
		results, err := store.Search(context.Background(), t.collection, embeddings[0], searchTopK, t.contentColumns, t.embeddingColumn)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			a.Log.Warn("knowledge base table search failed", "table", t.collection, "error", err)
			continue
		}
		succeeded++
		allResults = append(allResults, results...)
	}
	if succeeded == 0 {
		return "", fmt.Errorf("vector search failed: %w", firstErr)
	}

	if latestIntent {
		rerankByRecency(allResults)
	} else {
		sort.Slice(allResults, func(i, j int) bool { return allResults[i].Score > allResults[j].Score })
	}

	var parts []string
	for i, r := range allResults {
		if i < 5 {
			snippet := r.Content
			if len(snippet) > 120 {
				snippet = snippet[:120]
			}
			a.Log.Info("knowledge base search result", "rank", i, "score", r.Score, "snippet", snippet)
		}
		if r.Score < threshold {
			continue
		}
		if r.Content != "" {
			parts = append(parts, r.Content)
		}
		if len(parts) >= topK {
			break
		}
	}
	// Structured exact-match fast path: if the query names one of this KB's
	// own documents (project/product/policy — whatever the org titled it),
	// pull that document's chunks verbatim instead of trusting embedding
	// similarity alone to surface the right one. Prepended so the model sees
	// these first.
	exact := a.exactMatchKBChunks(kbID, userMessage)
	merged := make([]string, 0, len(exact)+len(parts))
	seen := map[string]bool{}
	for _, c := range exact {
		if seen[c] {
			continue
		}
		seen[c] = true
		merged = append(merged, c)
	}
	for _, c := range parts {
		if seen[c] {
			continue
		}
		seen[c] = true
		merged = append(merged, c)
	}

	if len(merged) == 0 {
		return "", nil
	}
	return strings.Join(merged, "\n---\n"), nil
}

// latestIntentRe matches queries asking for the newest/most recent entry
// ("latest project", "newest launch", "what's new", "recently announced").
var latestIntentRe = regexp.MustCompile(`(?i)\b(latest|newest|most recent(ly)?|recently (launch(ed|ing)?|added|announced|updated)|new(ly)?[\s-]+(launch(ed|ing)?|announc(ed|ement|ing))|new (project|development|launch)|upcoming|soon to launch|what'?s new)\b`)

func isLatestIntentQuery(query string) bool {
	return latestIntentRe.MatchString(query)
}

// chunkDateRe pulls a YYYY-MM-DD date out of a search result's content — a
// KB whose content_column includes a timestamp column (last_modified,
// created_at) renders it as text inline via CONCAT_WS, so this is readable
// straight off the already-fetched content with no extra query.
var chunkDateRe = regexp.MustCompile(`\b(20\d{2}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01]))\b`)

// latestDateInContent returns the most recent date mentioned in content, if
// any — a chunk can have several date columns concatenated in (e.g. both
// last_modified and created_at); the newest of those is the useful signal.
func latestDateInContent(content string) (time.Time, bool) {
	matches := chunkDateRe.FindAllString(content, -1)
	var best time.Time
	found := false
	for _, m := range matches {
		t, err := time.Parse("2006-01-02", m)
		if err != nil {
			continue
		}
		if !found || t.After(best) {
			best = t
			found = true
		}
	}
	return best, found
}

// rerankByRecency sorts search results so entries with a readable date in
// their content come first (most recent first), falling back to similarity
// score among same-date or undated entries. Pure embedding similarity
// doesn't reliably surface "the newest X" — a well-worded older page (e.g.
// one that literally says "first" or "launched in 2023") can out-rank the
// actual newest entry whose content just doesn't share that vocabulary with
// the query. Mutates results in place.
func rerankByRecency(results []vectorstore.SearchResult) {
	type dated struct {
		result  vectorstore.SearchResult
		date    time.Time
		hasDate bool
	}
	combined := make([]dated, len(results))
	for i, r := range results {
		d, ok := latestDateInContent(r.Content)
		combined[i] = dated{result: r, date: d, hasDate: ok}
	}
	sort.SliceStable(combined, func(i, j int) bool {
		a, b := combined[i], combined[j]
		if a.hasDate && b.hasDate {
			if !a.date.Equal(b.date) {
				return a.date.After(b.date)
			}
			return a.result.Score > b.result.Score
		}
		if a.hasDate != b.hasDate {
			return a.hasDate
		}
		return a.result.Score > b.result.Score
	})
	for i, c := range combined {
		results[i] = c.result
	}
}

// exactMatchKBChunks looks for a self-managed KB's own document names
// mentioned in query (case-insensitive substring match) and returns that
// document's chunks verbatim — a structured, exact-match fast path so facts
// about a specific named entity (a project, product, policy — whatever the
// org titled its documents) don't depend solely on embedding-similarity
// ranking finding the right chunk. No-op for KBs that aren't self-ingested
// (an org's own pre-existing vector table has no documents/chunks rows here).
func (a *App) exactMatchKBChunks(kbID uuid.UUID, query string) []string {
	var docs []models.Document
	if err := a.DB.Where("knowledge_base_id = ?", kbID).Find(&docs).Error; err != nil || len(docs) == 0 {
		return nil
	}
	lowerQuery := strings.ToLower(query)
	var matchedDocIDs []uuid.UUID
	for _, d := range docs {
		name := strings.ToLower(strings.TrimSpace(d.Name))
		if len(name) < 3 {
			continue
		}
		if strings.Contains(lowerQuery, name) {
			matchedDocIDs = append(matchedDocIDs, d.ID)
		}
	}
	if len(matchedDocIDs) == 0 {
		return nil
	}

	var chunks []models.DocumentChunk
	if err := a.DB.Where("document_id IN ?", matchedDocIDs).Order("chunk_index").Limit(10).Find(&chunks).Error; err != nil {
		return nil
	}
	out := make([]string, 0, len(chunks))
	for _, c := range chunks {
		if c.Content != "" {
			out = append(out, c.Content)
		}
	}
	return out
}

// generateOpenAIResponse generates a response using OpenAI API
func (a *App) generateOpenAIResponse(settings *models.ChatbotSettings, session *models.ChatbotSession, userMessage string, contextData string) (string, error) {
	url := "https://api.openai.com/v1/chat/completions"

	// Build messages array
	messages := []map[string]string{}

	// Build system prompt with context
	systemPrompt := personaSystemPrompt(settings.AI.SystemPrompt, session)
	if contextData != "" {
		if systemPrompt != "" {
			systemPrompt = systemPrompt + "\n\n" + contextData
		} else {
			systemPrompt = contextData
		}
	}

	// Add system prompt if configured
	if systemPrompt != "" {
		messages = append(messages, map[string]string{
			"role":    "system",
			"content": systemPrompt,
		})
	}

	// Add conversation history if enabled
	if settings.AI.IncludeHistory && session != nil {
		history := dedupeCurrentTurn(a.getSessionHistory(session.ID, settings.AI.HistoryLimit), userMessage)
		for _, msg := range history {
			role := "user"
			if msg.Direction == models.DirectionOutgoing {
				role = "assistant"
			}
			messages = append(messages, map[string]string{
				"role":    role,
				"content": msg.Message,
			})
		}
	}

	// Add current user message
	messages = append(messages, map[string]string{
		"role":    "user",
		"content": userMessage,
	})

	payload := map[string]any{
		"model":      settings.AI.Model,
		"messages":   messages,
		"max_tokens": settings.AI.MaxTokens,
	}

	if settings.AI.Temperature > 0 {
		payload["temperature"] = settings.AI.Temperature
	}

	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal payload: %w", err)
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonPayload))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+settings.AI.APIKey)

	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != 200 {
		var errResp struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &errResp)
		return "", fmt.Errorf("OpenAI API error: %s", errResp.Error.Message)
	}

	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}

	if len(result.Choices) > 0 {
		return strings.TrimSpace(result.Choices[0].Message.Content), nil
	}

	return "", fmt.Errorf("no response from OpenAI")
}

// generateAnthropicResponse generates a response using Anthropic API
func (a *App) generateAnthropicResponse(settings *models.ChatbotSettings, session *models.ChatbotSession, userMessage string, contextData string) (string, error) {
	url := "https://api.anthropic.com/v1/messages"

	// Build messages array
	messages := []map[string]string{}

	// Add conversation history if enabled
	if settings.AI.IncludeHistory && session != nil {
		history := dedupeCurrentTurn(a.getSessionHistory(session.ID, settings.AI.HistoryLimit), userMessage)
		for _, msg := range history {
			role := "user"
			if msg.Direction == models.DirectionOutgoing {
				role = "assistant"
			}
			messages = append(messages, map[string]string{
				"role":    role,
				"content": msg.Message,
			})
		}
	}

	// Add current user message
	messages = append(messages, map[string]string{
		"role":    "user",
		"content": userMessage,
	})

	payload := map[string]any{
		"model":      settings.AI.Model,
		"messages":   messages,
		"max_tokens": settings.AI.MaxTokens,
	}

	// Build system prompt with context
	systemPrompt := personaSystemPrompt(settings.AI.SystemPrompt, session)
	if contextData != "" {
		if systemPrompt != "" {
			systemPrompt = systemPrompt + "\n\n" + contextData
		} else {
			systemPrompt = contextData
		}
	}

	// Add system prompt if configured
	if systemPrompt != "" {
		payload["system"] = systemPrompt
	}

	if settings.AI.Temperature > 0 {
		payload["temperature"] = settings.AI.Temperature
	}

	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal payload: %w", err)
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonPayload))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", settings.AI.APIKey)
	req.Header.Set("anthropic-version", "2023-06-01")

	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != 200 {
		var errResp struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &errResp)
		return "", fmt.Errorf("anthropic API error: %s", errResp.Error.Message)
	}

	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}

	for _, content := range result.Content {
		if content.Type == "text" {
			return strings.TrimSpace(content.Text), nil
		}
	}

	return "", fmt.Errorf("no text response from Anthropic")
}

// generateGoogleResponse generates a response using Google Gemini API
func (a *App) generateGoogleResponse(settings *models.ChatbotSettings, session *models.ChatbotSession, userMessage string, contextData string) (string, error) {
	url := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent?key=%s",
		settings.AI.Model, settings.AI.APIKey)

	// Build contents array
	contents := []map[string]any{}

	// Add conversation history if enabled
	if settings.AI.IncludeHistory && session != nil {
		history := dedupeCurrentTurn(a.getSessionHistory(session.ID, settings.AI.HistoryLimit), userMessage)
		for _, msg := range history {
			role := "user"
			if msg.Direction == models.DirectionOutgoing {
				role = "model"
			}
			contents = append(contents, map[string]any{
				"role": role,
				"parts": []map[string]string{
					{"text": msg.Message},
				},
			})
		}
	}

	// Add current user message
	contents = append(contents, map[string]any{
		"role": "user",
		"parts": []map[string]string{
			{"text": userMessage},
		},
	})

	payload := map[string]any{
		"contents": contents,
		"generationConfig": map[string]any{
			"maxOutputTokens": settings.AI.MaxTokens,
		},
	}

	// Build system prompt with context
	systemPrompt := personaSystemPrompt(settings.AI.SystemPrompt, session)
	if contextData != "" {
		if systemPrompt != "" {
			systemPrompt = systemPrompt + "\n\n" + contextData
		} else {
			systemPrompt = contextData
		}
	}

	// Add system instruction if configured
	if systemPrompt != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]string{
				{"text": systemPrompt},
			},
		}
	}

	if settings.AI.Temperature > 0 {
		payload["generationConfig"].(map[string]any)["temperature"] = settings.AI.Temperature
	}

	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal payload: %w", err)
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonPayload))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != 200 {
		var errResp struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &errResp)
		return "", fmt.Errorf("google AI API error: %s", errResp.Error.Message)
	}

	var result struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}

	if len(result.Candidates) > 0 && len(result.Candidates[0].Content.Parts) > 0 {
		return strings.TrimSpace(result.Candidates[0].Content.Parts[0].Text), nil
	}

	return "", fmt.Errorf("no response from Google AI")
}

// dedupeCurrentTurn drops a trailing incoming history entry that's actually
// the current turn, already persisted by logSessionMessage before the
// provider call runs. Without this, every request sends userMessage twice —
// once as the last history item, once as the final appended turn.
func dedupeCurrentTurn(history []models.ChatbotSessionMessage, userMessage string) []models.ChatbotSessionMessage {
	if n := len(history); n > 0 {
		last := history[n-1]
		if last.Direction == models.DirectionIncoming && last.Message == userMessage {
			return history[:n-1]
		}
	}
	return history
}

// lastIncomingOutgoing scans history in chronological order and returns the
// last message seen in each direction (empty string if none).
func lastIncomingOutgoing(history []models.ChatbotSessionMessage) (incoming, outgoing string) {
	for _, m := range history {
		if m.Message == "" {
			continue
		}
		switch m.Direction {
		case models.DirectionIncoming:
			incoming = m.Message
		case models.DirectionOutgoing:
			outgoing = m.Message
		}
	}
	return incoming, outgoing
}

// correctionIntentRe matches messages where a user is flagging a prior bot
// reply as wrong, in English and common Hinglish/Hindi phrasing.
var correctionIntentRe = regexp.MustCompile(`(?i)(` +
	`wrong answer|that'?s (wrong|incorrect|not right|not correct)|` +
	`(this|that|ye|is) (is |ka )?(wrong|galat|incorrect)|` +
	`galat (hai|tha|jawab|answer|jankari|information)|` +
	`not correct|incorrect(ly)?|` +
	`actually,? (it'?s|the correct)|` +
	`sahi nahi(n)? (hai|tha)` +
	`)`)

func isCorrectionAttempt(msg string) bool {
	return correctionIntentRe.MatchString(msg)
}

// minCorrectionLen is the shortest a correction message can be and still be
// learned — filters out a bare complaint ("that's wrong!") that doesn't
// actually supply a replacement fact to remember.
const minCorrectionLen = 20

// maybeLearnFromCorrection checks whether userMessage is flagging the bot's
// last reply as wrong and supplying a replacement fact. If so — and the org
// has opted into AutoLearnEnabled — it saves the correction (applied to
// every future reply for this org from here on, via learnedFactsBlock) and
// returns an acknowledgement instead of a normal AI-generated reply. This is
// a deterministic check, not admin-reviewed: any WhatsApp user could attempt
// to feed in a false "correction", which is why it's off by default and the
// Guardrails UI lists every learned fact with a delete button.
func (a *App) maybeLearnFromCorrection(guardrails models.GuardrailsConfig, settings *models.ChatbotSettings, session *models.ChatbotSession, userMessage string) (reply string, ok bool) {
	if !guardrails.AutoLearnEnabled || session == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(userMessage)
	if len(trimmed) < minCorrectionLen || !isCorrectionAttempt(trimmed) {
		return "", false
	}

	history := dedupeCurrentTurn(a.getSessionHistory(session.ID, 6), userMessage)
	priorQuestion, priorAnswer := lastIncomingOutgoing(history)
	if priorAnswer == "" {
		return "", false
	}

	fact := models.LearnedFact{
		OrganizationID:  settings.OrganizationID,
		WhatsAppAccount: session.WhatsAppAccount,
		TriggerQuery:    priorQuestion,
		PriorAnswer:     priorAnswer,
		Correction:      trimmed,
		SourcePhone:     session.PhoneNumber,
	}
	if err := a.DB.Create(&fact).Error; err != nil {
		a.Log.Error("failed to save learned fact", "org_id", settings.OrganizationID, "error", err)
		return "", false
	}
	a.Log.Info("learned correction from user", "org_id", settings.OrganizationID, "phone", session.PhoneNumber)
	return "Thanks for the correction — I've noted that and will get it right next time!", true
}

// maxLearnedFacts bounds how many of an org's most recent corrections are
// injected into every reply's context — generous for real usage (these are
// rare, deliberate corrections, not routine traffic) while keeping the
// prompt bounded for an org that's accumulated a lot of history.
const maxLearnedFacts = 50

// learnedFactsBlock renders an org's most recent accepted corrections into a
// prompt-injectable block, so the bot applies them to every future reply.
func (a *App) learnedFactsBlock(orgID uuid.UUID) string {
	var facts []models.LearnedFact
	if err := a.DB.Where("organization_id = ?", orgID).Order("created_at DESC").Limit(maxLearnedFacts).Find(&facts).Error; err != nil || len(facts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## LEARNED CORRECTIONS (apply these over anything that conflicts)\n\n")
	for _, f := range facts {
		b.WriteString("- ")
		if f.TriggerQuery != "" {
			b.WriteString("For \"" + f.TriggerQuery + "\": ")
		}
		b.WriteString(f.Correction)
		b.WriteString("\n")
	}
	return b.String()
}

// getSessionHistory retrieves recent messages from the session
func (a *App) getSessionHistory(sessionID uuid.UUID, limit int) []models.ChatbotSessionMessage {
	var messages []models.ChatbotSessionMessage
	a.DB.Where("session_id = ?", sessionID).
		Order("created_at DESC").
		Limit(limit).
		Find(&messages)

	// Reverse to get chronological order
	for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
		messages[i], messages[j] = messages[j], messages[i]
	}

	return messages
}

// Reaction represents a reaction on a message
type Reaction struct {
	Emoji     string `json:"emoji"`
	FromPhone string `json:"from_phone,omitempty"` // Phone number if from contact
	FromUser  string `json:"from_user,omitempty"`  // User ID if from agent
}

// handleIncomingReaction handles incoming reaction messages from WhatsApp
func (a *App) handleIncomingReaction(account *models.WhatsAppAccount, fromPhone, messageWAMID, emoji, profileName string) {
	a.Log.Info("Handling incoming reaction",
		"from", fromPhone,
		"message_wamid", messageWAMID,
		"emoji", emoji,
	)

	// Find the message being reacted to
	// WhatsApp encodes phone numbers in the WAMID prefix, so the same message
	// has different WAMIDs from sender vs recipient perspective.
	// We match on the suffix after "FQIA" + 4 chars (type indicator like "ERgS" or "EhgU")
	var message models.Message
	if err := a.DB.Where("whats_app_message_id = ?", messageWAMID).First(&message).Error; err != nil {
		// Try matching on WAMID suffix (the unique message ID part)
		if idx := strings.Index(messageWAMID, "FQIA"); idx != -1 {
			// Extract suffix after "FQIA" + 4 char type indicator (e.g., "ERgS", "EhgU")
			suffixStart := idx + 8
			if suffixStart < len(messageWAMID) {
				suffix := messageWAMID[suffixStart:]
				if err := a.DB.Where("whats_app_message_id LIKE ?", "%"+suffix).First(&message).Error; err != nil {
					a.Log.Warn("Message not found for reaction", "wamid", messageWAMID, "suffix", suffix)
					return
				}
			} else {
				a.Log.Warn("Message not found for reaction - invalid WAMID format", "wamid", messageWAMID)
				return
			}
		} else {
			a.Log.Warn("Message not found for reaction - no FQIA pattern", "wamid", messageWAMID)
			return
		}
	}

	// Get or create contact
	contact, _, _ := contactutil.GetOrCreateContact(a.DB, account.OrganizationID, fromPhone, profileName)

	// Parse existing reactions from Metadata
	var metadata map[string]any
	if message.Metadata != nil {
		metadata = message.Metadata
	} else {
		metadata = make(map[string]any)
	}

	// Get or initialize reactions array
	var reactions []Reaction
	if reactionsRaw, ok := metadata["reactions"]; ok {
		if reactionsArray, ok := reactionsRaw.([]any); ok {
			for _, r := range reactionsArray {
				if rMap, ok := r.(map[string]any); ok {
					emoji, _ := rMap["emoji"].(string)
					reactions = append(reactions, Reaction{
						Emoji:     emoji,
						FromPhone: getStringFromMap(rMap, "from_phone"),
						FromUser:  getStringFromMap(rMap, "from_user"),
					})
				}
			}
		}
	}

	// Remove existing reaction from this contact (each contact can only have one reaction)
	var newReactions []Reaction
	for _, r := range reactions {
		if r.FromPhone != fromPhone {
			newReactions = append(newReactions, r)
		}
	}

	// Add new reaction if emoji is not empty (empty = remove reaction)
	if emoji != "" {
		newReactions = append(newReactions, Reaction{
			Emoji:     emoji,
			FromPhone: fromPhone,
		})
	}

	// Update metadata
	metadata["reactions"] = newReactions

	// Save to database
	if err := a.DB.Model(&message).Update("metadata", metadata).Error; err != nil {
		a.Log.Error("Failed to update message reactions", "error", err)
		return
	}

	a.Log.Info("Updated message reaction", "message_id", message.ID, "reactions_count", len(newReactions))

	// Broadcast via WebSocket
	a.broadcastReactionUpdate(account.OrganizationID, message.ID, contact.ID, newReactions)
}

// Helper function to safely get string from map
func getStringFromMap(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// ExtractedMessage holds the derived content fields of a message.
type ExtractedMessage struct {
	Text             string
	Type             string // may differ from msg.Type, e.g. "button_reply"
	Media            *MediaInfo
	ButtonID         string         // used by chatbot routing only
	FlowResponseData map[string]any // used by chatbot routing only
}

// extractMessageContent walks an IncomingTextMessage and returns the derived
// fields. Used by both the inbound and echo paths.
func (a *App) extractMessageContent(ctx context.Context, msg IncomingTextMessage, account *models.WhatsAppAccount) ExtractedMessage {
	extracted := ExtractedMessage{
		Type: msg.Type,
	}

	if msg.Type == "text" && msg.Text != nil {
		extracted.Text = msg.Text.Body
	} else if msg.Type == "button" && msg.Button != nil {
		// Template quick_reply button click — WhatsApp sends type "button"
		extracted.Text = msg.Button.Text
		extracted.ButtonID = msg.Button.Payload
		extracted.Type = "button_reply"
	} else if msg.Type == "interactive" && msg.Interactive != nil {
		// Handle button reply
		if msg.Interactive.ButtonReply != nil {
			extracted.Text = msg.Interactive.ButtonReply.Title
			extracted.ButtonID = msg.Interactive.ButtonReply.ID
			extracted.Type = "button_reply"
		}
		// Handle list reply
		if msg.Interactive.ListReply != nil {
			extracted.Text = msg.Interactive.ListReply.Title
			extracted.ButtonID = msg.Interactive.ListReply.ID
			extracted.Type = "button_reply"
		}
		// Handle WhatsApp Flow reply (nfm_reply)
		if msg.Interactive.NFMReply != nil {
			extracted.Text = msg.Interactive.NFMReply.Body
			extracted.Type = "nfm_reply"
			// Parse the response JSON to extract form data
			if msg.Interactive.NFMReply.ResponseJSON != "" {
				var responseData map[string]any
				if err := json.Unmarshal([]byte(msg.Interactive.NFMReply.ResponseJSON), &responseData); err != nil {
					a.Log.Error("Failed to parse flow response JSON", "error", err, "response_json", msg.Interactive.NFMReply.ResponseJSON)
				} else {
					extracted.FlowResponseData = responseData
					a.Log.Info("Parsed WhatsApp Flow response", "data", extracted.FlowResponseData)
				}
			}
		}
	} else if msg.Type == "image" && msg.Image != nil {
		// Handle image message
		extracted.Text = msg.Image.Caption
		extracted.Media = &MediaInfo{
			MediaMimeType: msg.Image.MimeType,
		}
		// Download and save media locally
		waAccount := a.toWhatsAppAccount(account)
		if localPath, err := a.DownloadAndSaveMedia(ctx, msg.Image.ID, msg.Image.MimeType, waAccount); err != nil {
			a.Log.Error("Failed to download image", "error", err, "media_id", msg.Image.ID)
		} else {
			extracted.Media.MediaURL = localPath
		}
	} else if msg.Type == "document" && msg.Document != nil {
		// Handle document message
		extracted.Text = msg.Document.Caption
		extracted.Media = &MediaInfo{
			MediaMimeType: msg.Document.MimeType,
			MediaFilename: msg.Document.Filename,
		}
		// Download and save media locally
		waAccount := a.toWhatsAppAccount(account)
		if localPath, err := a.DownloadAndSaveMedia(ctx, msg.Document.ID, msg.Document.MimeType, waAccount); err != nil {
			a.Log.Error("Failed to download document", "error", err, "media_id", msg.Document.ID)
		} else {
			extracted.Media.MediaURL = localPath
		}
	} else if msg.Type == "video" && msg.Video != nil {
		// Handle video message
		extracted.Text = msg.Video.Caption
		extracted.Media = &MediaInfo{
			MediaMimeType: msg.Video.MimeType,
		}
		// Download and save media locally
		waAccount := a.toWhatsAppAccount(account)
		if localPath, err := a.DownloadAndSaveMedia(ctx, msg.Video.ID, msg.Video.MimeType, waAccount); err != nil {
			a.Log.Error("Failed to download video", "error", err, "media_id", msg.Video.ID)
		} else {
			extracted.Media.MediaURL = localPath
		}
	} else if msg.Type == "audio" && msg.Audio != nil {
		// Handle audio message
		extracted.Media = &MediaInfo{
			MediaMimeType: msg.Audio.MimeType,
		}
		// Download and save media locally
		waAccount := a.toWhatsAppAccount(account)
		if localPath, err := a.DownloadAndSaveMedia(ctx, msg.Audio.ID, msg.Audio.MimeType, waAccount); err != nil {
			a.Log.Error("Failed to download audio", "error", err, "media_id", msg.Audio.ID)
		} else {
			extracted.Media.MediaURL = localPath
		}
	} else if msg.Type == "sticker" && msg.Sticker != nil {
		// Handle sticker message (treat like image)
		extracted.Media = &MediaInfo{
			MediaMimeType: msg.Sticker.MimeType,
		}
		// Download and save media locally
		waAccount := a.toWhatsAppAccount(account)
		if localPath, err := a.DownloadAndSaveMedia(ctx, msg.Sticker.ID, msg.Sticker.MimeType, waAccount); err != nil {
			a.Log.Error("Failed to download sticker", "error", err, "media_id", msg.Sticker.ID)
		} else {
			extracted.Media.MediaURL = localPath
		}
	} else if msg.Type == "location" && msg.Location != nil {
		// Handle location message - store as JSON in content
		locationData := map[string]any{
			"latitude":  msg.Location.Latitude,
			"longitude": msg.Location.Longitude,
		}
		if msg.Location.Name != "" {
			locationData["name"] = msg.Location.Name
		}
		if msg.Location.Address != "" {
			locationData["address"] = msg.Location.Address
		}
		if jsonBytes, err := json.Marshal(locationData); err == nil {
			extracted.Text = string(jsonBytes)
		}
	} else if msg.Type == "contacts" && len(msg.Contacts) > 0 {
		// Handle contacts message - store as JSON in content
		contactsData := make([]map[string]any, 0, len(msg.Contacts))
		for _, c := range msg.Contacts {
			contactVal := map[string]any{
				"name": c.Name.FormattedName,
			}
			if len(c.Phones) > 0 {
				phones := make([]string, 0, len(c.Phones))
				for _, p := range c.Phones {
					phones = append(phones, p.Phone)
				}
				contactVal["phones"] = phones
			}
			contactsData = append(contactsData, contactVal)
		}
		if jsonBytes, err := json.Marshal(contactsData); err == nil {
			extracted.Text = string(jsonBytes)
		}
	}

	return extracted
}

// MediaInfo holds media-related information for an incoming message
type MediaInfo struct {
	MediaURL      string
	MediaMimeType string
	MediaFilename string
}

// saveIncomingMessage saves an incoming message to the messages table
func (a *App) saveIncomingMessage(account *models.WhatsAppAccount, contact *models.Contact, whatsappMsgID, msgType, content string, mediaInfo *MediaInfo, replyToWAMID string) {
	now := time.Now()

	message := models.Message{
		BaseModel:         models.BaseModel{ID: uuid.New()},
		OrganizationID:    account.OrganizationID,
		WhatsAppAccount:   account.Name,
		ContactID:         contact.ID,
		WhatsAppMessageID: whatsappMsgID,
		Direction:         models.DirectionIncoming,
		MessageType:       models.MessageType(msgType),
		Content:           content,
		Status:            models.MessageStatusReceived,
	}

	// Handle reply context - look up the original message by WhatsApp message ID
	if replyToWAMID != "" {
		var replyToMsg models.Message
		if err := a.DB.Where("whats_app_message_id = ?", replyToWAMID).First(&replyToMsg).Error; err == nil {
			message.IsReply = true
			message.ReplyToMessageID = &replyToMsg.ID
		} else {
			a.Log.Warn("Reply-to message not found", "reply_to_wamid", replyToWAMID)
		}
	}

	// Add media fields if present
	if mediaInfo != nil {
		message.MediaURL = mediaInfo.MediaURL
		message.MediaMimeType = mediaInfo.MediaMimeType
		message.MediaFilename = mediaInfo.MediaFilename
	}

	if err := a.DB.Create(&message).Error; err != nil {
		a.Log.Error("Failed to save incoming message", "error", err)
		return
	}

	// If the chatbot will handle this conversation (enabled + no active
	// agent transfer), pre-mark the message as read so the contact-list
	// unread badge doesn't briefly flash before the bot's reply arrives.
	// See issue #280.
	if a.willChatbotHandle(account, contact) {
		a.DB.Model(&models.Message{}).Where("id = ?", message.ID).
			Update("status", models.MessageStatusRead)
		message.Status = models.MessageStatusRead
	}

	// Update contact's last message info
	preview := content
	if len(preview) > 100 {
		preview = preview[:97] + "..."
	}
	if msgType != "text" && msgType != "button_reply" && msgType != "nfm_reply" {
		preview = "[" + msgType + "]"
	}

	a.DB.Model(contact).Updates(map[string]any{
		"last_message_at":      now,
		"last_message_preview": preview,
		"is_read":              false,
		"whats_app_account":    account.Name,
		"last_inbound_at":      now,
	})

	a.Log.Info("Saved incoming message", "message_id", message.ID, "contact_id", contact.ID, "media_url", message.MediaURL)

	// Broadcast new message via WebSocket
	a.broadcastNewMessage(account.OrganizationID, &message, contact)

	// Dispatch webhook for incoming message
	a.DispatchWebhook(account.OrganizationID, models.WebhookEventMessageIncoming, MessageEventData{
		MessageID:       message.ID.String(),
		ContactID:       contact.ID.String(),
		ContactPhone:    contact.PhoneNumber,
		ContactName:     contact.ProfileName,
		MessageType:     models.MessageType(msgType),
		Content:         content,
		WhatsAppAccount: account.Name,
		Direction:       models.DirectionIncoming,
	})
}

// isWithinBusinessHours checks if current time is within configured business hours
func (a *App) isWithinBusinessHours(businessHours models.JSONBArray) bool {
	now := time.Now()
	currentDay := int(now.Weekday()) // 0 = Sunday, 1 = Monday, etc.
	currentTime := now.Format("15:04")

	for _, bh := range businessHours {
		bhMap, ok := bh.(map[string]any)
		if !ok {
			continue
		}

		// Get day (0-6, Sunday-Saturday)
		day, ok := bhMap["day"].(float64)
		if !ok {
			continue
		}

		if int(day) != currentDay {
			continue
		}

		// Check if enabled for this day
		enabled, ok := bhMap["enabled"].(bool)
		if !ok || !enabled {
			return false // Day exists but is disabled
		}

		// Get start and end times
		startTime, ok := bhMap["start_time"].(string)
		if !ok {
			continue
		}
		endTime, ok := bhMap["end_time"].(string)
		if !ok {
			continue
		}

		// Compare times (simple string comparison works for HH:MM format)
		if currentTime >= startTime && currentTime <= endTime {
			return true
		}
		return false // Found the day but outside hours
	}

	// If no matching day found, assume outside business hours
	return false
}
