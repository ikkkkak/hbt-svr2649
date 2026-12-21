package whatsapp

// Minimal client for the official WhatsApp Business Cloud API (Meta Graph API).
//
// Configuration (environment variables):
//   WHATSAPP_ACCESS_TOKEN      permanent System User token (whatsapp_business_messaging +
//                              whatsapp_business_management permissions)
//   WHATSAPP_PHONE_NUMBER_ID   the sending number's "Phone number ID" (not the number itself)
//   WHATSAPP_WABA_ID           WhatsApp Business Account ID (to list templates)
//   WHATSAPP_APP_SECRET        Meta app secret (verifies webhook signatures)
//   WHATSAPP_WEBHOOK_VERIFY_TOKEN  any random string, also typed in Meta's webhook settings
//   WHATSAPP_GRAPH_VERSION     optional, default v21.0
//   WHATSAPP_SEND_RATE_PER_SEC optional, default 10 (Cloud API allows up to 80/s)

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	AccessToken   string
	PhoneNumberID string
	WABAID        string
	AppSecret     string
	VerifyToken   string
	GraphVersion  string
	RatePerSec    int
}

func LoadConfig() Config {
	c := Config{
		AccessToken:   strings.TrimSpace(os.Getenv("WHATSAPP_ACCESS_TOKEN")),
		PhoneNumberID: strings.TrimSpace(os.Getenv("WHATSAPP_PHONE_NUMBER_ID")),
		WABAID:        strings.TrimSpace(os.Getenv("WHATSAPP_WABA_ID")),
		AppSecret:     strings.TrimSpace(os.Getenv("WHATSAPP_APP_SECRET")),
		VerifyToken:   strings.TrimSpace(os.Getenv("WHATSAPP_WEBHOOK_VERIFY_TOKEN")),
		GraphVersion:  strings.TrimSpace(os.Getenv("WHATSAPP_GRAPH_VERSION")),
		RatePerSec:    10,
	}
	if c.GraphVersion == "" {
		c.GraphVersion = "v21.0"
	}
	if n, err := strconv.Atoi(os.Getenv("WHATSAPP_SEND_RATE_PER_SEC")); err == nil && n > 0 {
		if n > 80 {
			n = 80
		}
		c.RatePerSec = n
	}
	return c
}

// CanSend reports whether outgoing messages can be sent.
func (c Config) CanSend() bool { return c.AccessToken != "" && c.PhoneNumberID != "" }

var httpClient = &http.Client{Timeout: 20 * time.Second}

// graphBase is overridden in tests.
var graphBase = "https://graph.facebook.com/"

// TemplateMessage is one template send. BodyParams fill {{1}}, {{2}}… of the body.
type TemplateMessage struct {
	To             string // "222XXXXXXXX"
	TemplateName   string
	Language       string // e.g. "ar", "fr", "en_US"
	HeaderImageURL string
	BodyParams     []string
	ButtonURLParam string // fills {{1}} of the first URL button
}

// APIError is an error returned by the Graph API.
type APIError struct {
	HTTPStatus int
	Code       int
	Subcode    int
	Title      string
	Message    string
	Details    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("whatsapp api %d (code %d): %s %s", e.HTTPStatus, e.Code, e.Message, e.Details)
}

// Retryable: throttling, temporary outages and network errors — not bad numbers or templates.
func (e *APIError) Retryable() bool {
	switch e.Code {
	case 4, 80007, 130429, 131000, 131016, 131056, 133004:
		return true
	}
	return e.HTTPStatus >= 500
}

type graphError struct {
	Error struct {
		Message        string `json:"message"`
		Type           string `json:"type"`
		Code           int    `json:"code"`
		ErrorSubcode   int    `json:"error_subcode"`
		ErrorUserTitle string `json:"error_user_title"`
		ErrorData      struct {
			Details string `json:"details"`
		} `json:"error_data"`
	} `json:"error"`
}

func (c Config) graphURL(path string) string {
	return graphBase + c.GraphVersion + "/" + strings.TrimPrefix(path, "/")
}

func (c Config) do(ctx context.Context, method, url string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.AccessToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return &APIError{HTTPStatus: 0, Code: 0, Message: "network error", Details: err.Error()}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		var ge graphError
		_ = json.Unmarshal(raw, &ge)
		e := &APIError{
			HTTPStatus: resp.StatusCode,
			Code:       ge.Error.Code,
			Subcode:    ge.Error.ErrorSubcode,
			Title:      ge.Error.ErrorUserTitle,
			Message:    ge.Error.Message,
			Details:    ge.Error.ErrorData.Details,
		}
		if e.Message == "" {
			e.Message = strings.TrimSpace(string(raw))
			if len(e.Message) > 300 {
				e.Message = e.Message[:300]
			}
		}
		return e
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// SendTemplate sends one template message and returns the WhatsApp message id ("wamid.…").
func (c Config) SendTemplate(ctx context.Context, m TemplateMessage) (string, error) {
	components := []map[string]any{}
	if m.HeaderImageURL != "" {
		components = append(components, map[string]any{
			"type": "header",
			"parameters": []map[string]any{
				{"type": "image", "image": map[string]any{"link": m.HeaderImageURL}},
			},
		})
	}
	if len(m.BodyParams) > 0 {
		params := make([]map[string]any, 0, len(m.BodyParams))
		for _, p := range m.BodyParams {
			p = strings.TrimSpace(p)
			if p == "" {
				p = "-" // the API rejects empty parameters
			}
			// Template parameters may not contain newlines/tabs or 4+ consecutive spaces.
			p = strings.Join(strings.Fields(p), " ")
			params = append(params, map[string]any{"type": "text", "text": p})
		}
		components = append(components, map[string]any{"type": "body", "parameters": params})
	}
	if m.ButtonURLParam != "" {
		components = append(components, map[string]any{
			"type": "button", "sub_type": "url", "index": "0",
			"parameters": []map[string]any{{"type": "text", "text": m.ButtonURLParam}},
		})
	}
	tpl := map[string]any{
		"name":     m.TemplateName,
		"language": map[string]any{"code": m.Language},
	}
	if len(components) > 0 {
		tpl["components"] = components
	}
	body := map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                m.To,
		"type":              "template",
		"template":          tpl,
	}
	var out struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := c.do(ctx, http.MethodPost, c.graphURL(c.PhoneNumberID+"/messages"), body, &out); err != nil {
		return "", err
	}
	if len(out.Messages) == 0 || out.Messages[0].ID == "" {
		return "", &APIError{HTTPStatus: 200, Message: "no message id in response"}
	}
	return out.Messages[0].ID, nil
}

// Template is an approved/pending message template from WhatsApp Manager.
type Template struct {
	Name       string `json:"name"`
	Language   string `json:"language"`
	Status     string `json:"status"`
	Category   string `json:"category"`
	Components []struct {
		Type    string `json:"type"`
		Format  string `json:"format,omitempty"`
		Text    string `json:"text,omitempty"`
		Buttons []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			URL  string `json:"url,omitempty"`
		} `json:"buttons,omitempty"`
	} `json:"components"`
}

// ListTemplates returns the account's templates (needs WHATSAPP_WABA_ID).
func (c Config) ListTemplates(ctx context.Context) ([]Template, error) {
	if c.WABAID == "" {
		return nil, fmt.Errorf("WHATSAPP_WABA_ID is not set")
	}
	var all []Template
	url := c.graphURL(c.WABAID + "/message_templates?fields=name,language,status,category,components&limit=100")
	for page := 0; page < 10 && url != ""; page++ {
		var out struct {
			Data   []Template `json:"data"`
			Paging struct {
				Next string `json:"next"`
			} `json:"paging"`
		}
		if err := c.do(ctx, http.MethodGet, url, nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Data...)
		url = out.Paging.Next
	}
	return all, nil
}

// SendListingMessage sends a normal (non-template) message: the photo with a
// caption, or text with a link preview when there is no photo. WhatsApp only
// accepts this within 24 h of the recipient's last message to the business
// number (error 131047 otherwise).
func (c Config) SendListingMessage(ctx context.Context, to, imageURL, text string) (string, error) {
	body := map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                to,
	}
	if imageURL != "" {
		if len(text) > 1024 { // caption limit
			text = text[:1021] + "..."
		}
		body["type"] = "image"
		body["image"] = map[string]any{"link": imageURL, "caption": text}
	} else {
		body["type"] = "text"
		body["text"] = map[string]any{"body": text, "preview_url": true}
	}
	var out struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := c.do(ctx, http.MethodPost, c.graphURL(c.PhoneNumberID+"/messages"), body, &out); err != nil {
		return "", err
	}
	if len(out.Messages) == 0 || out.Messages[0].ID == "" {
		return "", &APIError{HTTPStatus: 200, Message: "no message id in response"}
	}
	return out.Messages[0].ID, nil
}
