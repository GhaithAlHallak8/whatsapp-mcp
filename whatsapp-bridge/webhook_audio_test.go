package main

import (
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestHandleMessage_ForwardsAudioMetadata(t *testing.T) {
	for _, ptt := range []bool{true, false} {
		t.Run(map[bool]string{true: "voice note", false: "audio file"}[ptt], func(t *testing.T) {
			t.Setenv("WHATSAPP_AUTO_DOWNLOAD_MEDIA", "false")
			t.Setenv("WEBHOOK_ENABLED", "true")
			t.Setenv("WEBHOOK_FORWARD_AUDIO", "true")
			srv, webhookCh := captureWebhook(t)
			t.Setenv("WEBHOOK_URL", srv.URL)

			handleMessage(newTestClient(&mockLIDStore{}), newTestMessageStore(t), audioTestMessage(ptt), testLogger())

			select {
			case p := <-webhookCh:
				if p.MediaType != "audio" || p.MessageID != "test-audio-001" || p.ChatJID != phonePN.String() {
					t.Fatalf("audio webhook lost identifiers: %+v", p)
				}
				if p.MimeType != "audio/ogg; codecs=opus" || p.MediaFilename == "" {
					t.Errorf("mime/filename = %q/%q", p.MimeType, p.MediaFilename)
				}
				if p.VoiceNote == nil || *p.VoiceNote != ptt {
					t.Errorf("voiceNote = %v, want %v", p.VoiceNote, ptt)
				}
				if p.DurationSeconds == nil || *p.DurationSeconds != 7 {
					t.Errorf("durationSeconds = %v, want 7", p.DurationSeconds)
				}
				if p.MediaBase64 != "" {
					t.Error("audio webhook must not carry audio bytes")
				}
				if p.SenderName != "Ada" {
					t.Errorf("senderName = %q, want Ada", p.SenderName)
				}
			default:
				t.Fatal("expected an audio webhook")
			}
		})
	}
}

func audioTestMessage(ptt bool) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: phonePN, Sender: phonePN},
			ID:            "test-audio-001",
			PushName:      "Ada",
			Timestamp:     time.Now(),
		},
		Message: &waProto.Message{AudioMessage: &waProto.AudioMessage{
			URL:      proto.String("https://example.invalid/audio"),
			MediaKey: []byte("test-media-key"),
			Mimetype: proto.String("audio/ogg; codecs=opus"),
			Seconds:  proto.Uint32(7),
			PTT:      proto.Bool(ptt),
		}},
	}
}

func TestHandleMessage_AudioNotForwardedByDefault(t *testing.T) {
	t.Setenv("WHATSAPP_AUTO_DOWNLOAD_MEDIA", "false")
	t.Setenv("WEBHOOK_ENABLED", "true")
	srv, webhookCh := captureWebhook(t)
	t.Setenv("WEBHOOK_URL", srv.URL)
	handleMessage(newTestClient(&mockLIDStore{}), newTestMessageStore(t), audioTestMessage(true), testLogger())
	select {
	case p := <-webhookCh:
		t.Fatalf("audio forwarded without WEBHOOK_FORWARD_AUDIO: %+v", p)
	default:
	}
}
