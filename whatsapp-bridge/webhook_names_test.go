package main

import (
	"context"
	"testing"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// mockContactStore returns canned contact info by JID.
type mockContactStore struct {
	store.NoopStore
	contacts map[types.JID]types.ContactInfo
}

func (m *mockContactStore) GetContact(_ context.Context, jid types.JID) (types.ContactInfo, error) {
	return m.contacts[jid], nil
}

func newMockContactStore(contacts map[types.JID]types.ContactInfo) *mockContactStore {
	return &mockContactStore{contacts: contacts}
}

func TestWebhookDisplayNames(t *testing.T) {
	phone := types.NewJID("15551234567", types.DefaultUserServer)
	lid := types.NewJID("98765432101234", types.HiddenUserServer)
	group := types.NewJID("120363000000000000", types.GroupServer)

	tests := []struct {
		name       string
		contacts   map[types.JID]types.ContactInfo
		info       types.MessageInfo
		chat       types.JID
		sender     types.JID
		storedName string
		wantChat   string
		wantSender string
	}{
		{
			name:       "address-book name wins over push name",
			contacts:   map[types.JID]types.ContactInfo{phone: {Found: true, FullName: "Ada Lovelace", PushName: "ada"}},
			info:       types.MessageInfo{MessageSource: types.MessageSource{Sender: phone}, PushName: "ada"},
			chat:       phone,
			sender:     phone,
			storedName: "Ada Lovelace",
			wantChat:   "Ada Lovelace",
			wantSender: "Ada Lovelace",
		},
		{
			name:       "LID sender found under its LID",
			contacts:   map[types.JID]types.ContactInfo{lid: {Found: true, FullName: "Grace"}},
			info:       types.MessageInfo{MessageSource: types.MessageSource{Sender: lid, Chat: group, IsGroup: true}},
			chat:       group,
			sender:     phone,
			storedName: "Family",
			wantChat:   "Family",
			wantSender: "Grace",
		},
		{
			name:       "push name when no contact",
			info:       types.MessageInfo{MessageSource: types.MessageSource{Sender: phone}, PushName: "  Bob  "},
			chat:       group,
			sender:     phone,
			storedName: "Group 120363000000000000",
			wantChat:   "",
			wantSender: "Bob",
		},
		{
			name:       "placeholder chat names are dropped",
			info:       types.MessageInfo{MessageSource: types.MessageSource{Sender: phone}},
			chat:       lid,
			sender:     phone,
			storedName: phone.User,
			wantChat:   "",
			wantSender: "",
		},
		{
			name:       "own messages have no sender name",
			contacts:   map[types.JID]types.ContactInfo{phone: {Found: true, FullName: "Me"}},
			info:       types.MessageInfo{MessageSource: types.MessageSource{Sender: phone, IsFromMe: true}, PushName: "Me"},
			chat:       group,
			sender:     phone,
			storedName: "Family",
			wantChat:   "Family",
			wantSender: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestClient(&mockLIDStore{})
			client.Store.Contacts = newMockContactStore(tt.contacts)
			gotChat, gotSender := webhookDisplayNames(client, tt.info, tt.chat, tt.sender, tt.storedName)
			if gotChat != tt.wantChat || gotSender != tt.wantSender {
				t.Fatalf("got (%q, %q), want (%q, %q)", gotChat, gotSender, tt.wantChat, tt.wantSender)
			}
		})
	}
}

func TestSendMessageWebhookSerializesDisplayNames(t *testing.T) {
	t.Setenv("WEBHOOK_ENABLED", "true")
	srv, rawCh := captureRawWebhook(t)
	t.Setenv("WEBHOOK_URL", srv.URL)

	sendMessageWebhook(WebhookPayload{
		Sender: "15551234567", Content: "hi", ChatJID: "120363000000000000@g.us",
		MessageID: "3EB0", ChatName: "Family", SenderName: "Ada",
	}, "")

	raw := <-rawCh
	if raw["chatName"] != "Family" || raw["senderName"] != "Ada" {
		t.Fatalf("chatName/senderName = %v/%v, want Family/Ada", raw["chatName"], raw["senderName"])
	}

	sendMessageWebhook(WebhookPayload{Sender: "15551234567", Content: "hi", ChatJID: "15551234567@s.whatsapp.net"}, "")
	raw = <-rawCh
	if _, ok := raw["chatName"]; ok {
		t.Fatalf("empty chatName should be omitted: %v", raw)
	}
	if _, ok := raw["senderName"]; ok {
		t.Fatalf("empty senderName should be omitted: %v", raw)
	}
}
