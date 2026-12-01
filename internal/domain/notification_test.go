package domain

import (
	"strings"
	"testing"
	"time"
)

func TestRenderApprovalMessage(t *testing.T) {
	full := RenderApprovalMessage("Cloak of Flames", "Icefear", 5, 5, "handled at raid")
	for _, want := range []string{
		"Your request for:\n\nCloak of Flames",
		"Character:\nIcefear",
		"Quantity:\n5",
		"has been approved and sent to your parcel.",
		"Officer Note:\nhandled at raid",
	} {
		if !strings.Contains(full, want) {
			t.Fatalf("approval message missing %q:\n%s", want, full)
		}
	}
	if strings.Contains(full, "5 of 5") {
		t.Fatalf("a covered approval must not render a of b: %s", full)
	}
	// The character block follows the item and precedes the quantity, so the
	// member reads which character before the amount.
	if strings.Index(full, "Character:\nIcefear") > strings.Index(full, "Quantity:") {
		t.Fatalf("character rendered after the quantity:\n%s", full)
	}

	short := RenderApprovalMessage("Cloak of Flames", "Icefear", 3, 5, "")
	if !strings.Contains(short, "Quantity:\n3 of 5") {
		t.Fatalf("short issue did not render 3 of 5:\n%s", short)
	}
	if strings.Contains(short, "Officer Note") {
		t.Fatalf("empty note rendered an Officer Note block:\n%s", short)
	}

	// An empty character snapshot omits the block instead of printing a label
	// with no value. Member requests always carry a validated snapshot, so this
	// is defensive only.
	if blank := RenderApprovalMessage("Cloak of Flames", "   ", 1, 1, ""); strings.Contains(blank, "Character:") {
		t.Fatalf("an empty character snapshot rendered a Character block:\n%s", blank)
	}
}

func TestRenderDenialMessageAlwaysCarriesTheReason(t *testing.T) {
	text := RenderDenialMessage("Cloak of Flames", "Icefear", 4, "no stock this lockout")
	for _, want := range []string{
		"Your request for:\n\nCloak of Flames",
		"Character:\nIcefear",
		"Quantity:\n4", "has been denied.", "Officer Note:\nno stock this lockout",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("denial message missing %q:\n%s", want, text)
		}
	}
	if strings.Index(text, "Character:\nIcefear") > strings.Index(text, "Quantity:") {
		t.Fatalf("character rendered after the quantity:\n%s", text)
	}
	if blank := RenderDenialMessage("Cloak of Flames", "", 4, "no stock"); strings.Contains(blank, "Character:") {
		t.Fatalf("an empty character snapshot rendered a Character block:\n%s", blank)
	}
}

func TestRenderManualMessagePrefixesTheGuild(t *testing.T) {
	text := RenderManualMessage("Aeternus", "  raid starts at eight  ")
	if text != "Message from Aeternus:\n\nraid starts at eight" {
		t.Fatalf("manual message = %q", text)
	}
	if !strings.HasPrefix(RenderManualMessage("", "hi"), "Message from GuildBank:") {
		t.Fatal("an empty guild name did not fall back to GuildBank")
	}
}

func TestNormalizeManualMessage(t *testing.T) {
	got, err := NormalizeManualMessage("  line one\r\nline two  ")
	if err != nil {
		t.Fatalf("valid message rejected: %v", err)
	}
	if got != "line one\nline two" {
		t.Fatalf("normalized = %q", got)
	}

	if _, err := NormalizeManualMessage("   \n  "); err == nil {
		t.Fatal("a blank message was accepted")
	}
	tooLong := strings.Repeat("a", NotificationManualMaxRunes+1)
	if _, err := NormalizeManualMessage(tooLong); err == nil {
		t.Fatal("an oversized message was accepted")
	}
	if _, err := NormalizeManualMessage(strings.Repeat("a", NotificationManualMaxRunes)); err != nil {
		t.Fatalf("the 1500-rune bound was rejected: %v", err)
	}
	if _, err := NormalizeManualMessage("bad\x00byte"); err == nil {
		t.Fatal("a control character was accepted")
	}
}

func TestValidateNotificationNonce(t *testing.T) {
	if err := ValidateNotificationNonce("abcdefghijklmnop"); err != nil {
		t.Fatalf("16 URL-safe characters rejected: %v", err)
	}
	for _, bad := range []string{"", "short", "has spaces here!!", strings.Repeat("a", 65), "abc/def+ghi=jkl"} {
		if err := ValidateNotificationNonce(bad); err == nil {
			t.Fatalf("nonce %q was accepted", bad)
		}
	}
}

func TestNotificationDedupeKeys(t *testing.T) {
	if got := RequestNotificationDedupeKey(12, true); got != "request:12:approved" {
		t.Fatalf("approved key = %q", got)
	}
	if got := RequestNotificationDedupeKey(12, false); got != "request:12:denied" {
		t.Fatalf("denied key = %q", got)
	}
	if got := ManualNotificationDedupeKey(3, 7, "abcdefghijklmnop"); got != "manual:3:7:abcdefghijklmnop" {
		t.Fatalf("manual key = %q", got)
	}
	if got := NotificationSubjectID(42); got != "42" {
		t.Fatalf("subject id = %q", got)
	}
}

func TestNotificationTypeAndStatusAllowlists(t *testing.T) {
	for _, kind := range NotificationTypes {
		if !kind.Valid() {
			t.Fatalf("listed type %q is not valid", kind)
		}
	}
	if NotificationType("APPROVED").Valid() {
		t.Fatal("an unknown type is valid")
	}
	for _, status := range NotificationStatuses {
		if !status.Valid() {
			t.Fatalf("listed status %q is not valid", status)
		}
	}
	for _, status := range []NotificationStatus{NotificationSent, NotificationFailed, NotificationSkipped, NotificationExpired} {
		if !status.Terminal() {
			t.Fatalf("%q is not terminal", status)
		}
	}
	for _, status := range []NotificationStatus{NotificationPending, NotificationSending} {
		if status.Terminal() {
			t.Fatalf("%q is terminal", status)
		}
	}
	if NotificationSubjectType("Items").Valid() {
		t.Fatal("an unknown subject type is valid")
	}
	if NotificationLifetime != 24*time.Hour {
		t.Fatalf("lifetime = %s", NotificationLifetime)
	}
}
