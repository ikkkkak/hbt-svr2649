package models

import "time"

// WhatsApp broadcast campaigns sent from the admin dashboard through the
// official WhatsApp Business Cloud API (Meta). Business-initiated messages must
// use a pre-approved template; delivery state comes back through the webhook.

// Campaign statuses
const (
	WACampaignQueued    = "queued"
	WACampaignSending   = "sending"
	WACampaignCompleted = "completed"
	WACampaignCancelled = "cancelled"
)

// Per-recipient message statuses (in delivery order; failed/cancelled are terminal).
const (
	WAMsgQueued    = "queued"    // waiting for the sender worker
	WAMsgSending   = "sending"   // claimed by the worker
	WAMsgSent      = "sent"      // accepted by WhatsApp (single grey tick)
	WAMsgDelivered = "delivered" // reached the phone (double grey tick)
	WAMsgRead      = "read"      // opened (blue ticks; only if read receipts are on)
	WAMsgFailed    = "failed"    // could not be delivered (see ErrorCode/ErrorTitle)
	WAMsgCancelled = "cancelled" // campaign cancelled before sending
)

type WhatsAppCampaign struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	CreatedByUserID uint   `json:"created_by_user_id" gorm:"index"`
	Name            string `json:"name" gorm:"size:160"`

	// Template (must be APPROVED in WhatsApp Manager)
	TemplateName     string `json:"template_name" gorm:"size:512"`
	TemplateLanguage string `json:"template_language" gorm:"size:16"`
	// JSON array of body {{n}} values; "{first_name}" is replaced per recipient.
	BodyParams string `json:"body_params" gorm:"type:text"`
	// Optional image header (public https URL).
	HeaderImageURL string `json:"header_image_url" gorm:"type:text"`
	// Optional dynamic URL button suffix (e.g. share code for https://meskeny.com/p/{{1}}).
	ButtonURLParam string `json:"button_url_param" gorm:"size:255"`

	// Property campaigns: which listing is being promoted.
	ListingKind string `json:"listing_kind" gorm:"size:8"` // rent | sale | land
	ListingID   uint   `json:"listing_id"`

	Audience string `json:"audience" gorm:"size:16"` // all | hosts | brokers | custom

	Status            string     `json:"status" gorm:"size:16;index"`
	TotalRecipients   int        `json:"total_recipients"`
	InvalidNumbers    int        `json:"invalid_numbers"`
	SkippedOptOut     int        `json:"skipped_opt_out"`
	DuplicatesSkipped int        `json:"duplicates_skipped"`
	StartedAt         *time.Time `json:"started_at"`
	CompletedAt       *time.Time `json:"completed_at"`
}

func (WhatsAppCampaign) TableName() string { return "whatsapp_campaigns" }

type WhatsAppMessage struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	CampaignID uint  `json:"campaign_id" gorm:"not null;uniqueIndex:idx_wa_msg_campaign_phone;index:idx_wa_msg_campaign_status"`
	UserID     *uint `json:"user_id" gorm:"index"`
	// E.164 digits without "+": "222" + 8-digit Mauritanian number.
	Phone     string `json:"phone" gorm:"size:20;not null;uniqueIndex:idx_wa_msg_campaign_phone;index"`
	FirstName string `json:"first_name" gorm:"size:120"`

	Status      string `json:"status" gorm:"size:16;not null;index:idx_wa_msg_campaign_status;index"`
	WAMessageID string `json:"wa_message_id" gorm:"size:128;index"` // "wamid.…" returned by the API
	Attempts    int    `json:"attempts"`

	ErrorCode   int    `json:"error_code"`
	ErrorTitle  string `json:"error_title" gorm:"size:255"`
	ErrorDetail string `json:"error_detail" gorm:"type:text"`

	SentAt      *time.Time `json:"sent_at"`
	DeliveredAt *time.Time `json:"delivered_at"`
	ReadAt      *time.Time `json:"read_at"`
	FailedAt    *time.Time `json:"failed_at"`
}

func (WhatsAppMessage) TableName() string { return "whatsapp_messages" }

// WhatsAppOptOut — numbers that replied STOP (or were removed by an admin).
// Never message them again.
type WhatsAppOptOut struct {
	Phone     string    `json:"phone" gorm:"primaryKey;size:20"`
	CreatedAt time.Time `json:"created_at"`
	Source    string    `json:"source" gorm:"size:32"` // reply_stop | admin
}

func (WhatsAppOptOut) TableName() string { return "whatsapp_opt_outs" }
