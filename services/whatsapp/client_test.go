package whatsapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSendListingMessagePayload(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		_ = json.Unmarshal(raw, &b)
		got = append(got, b)
		if r.URL.Path != "/v21.0/PNID/messages" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("bad request %s %s", r.URL.Path, r.Header.Get("Authorization"))
		}
		fmt.Fprint(w, `{"messages":[{"id":"wamid.X"}]}`)
	}))
	defer srv.Close()
	old := graphBase
	graphBase = srv.URL + "/"
	defer func() { graphBase = old }()
	c := Config{AccessToken: "tok", PhoneNumberID: "PNID", GraphVersion: "v21.0"}

	id, err := c.SendListingMessage(context.Background(), "22246123456", "https://x/y.jpg", "🏠 *شقة*\n👉 https://meskeny.com/p/ABC")
	if err != nil || id != "wamid.X" {
		t.Fatalf("send: %v %s", err, id)
	}
	if got[0]["type"] != "image" || got[0]["to"] != "22246123456" {
		t.Errorf("image payload: %v", got[0])
	}
	img := got[0]["image"].(map[string]any)
	if img["link"] != "https://x/y.jpg" || img["caption"] == "" {
		t.Errorf("image fields: %v", img)
	}
	if _, err := c.SendListingMessage(context.Background(), "22246123456", "", "hi https://meskeny.com/p/ABC"); err != nil {
		t.Fatal(err)
	}
	txt := got[1]["text"].(map[string]any)
	if got[1]["type"] != "text" || txt["preview_url"] != true {
		t.Errorf("text payload: %v", got[1])
	}
}
