package domain

import "testing"

func TestCanonicalItemSlotRoundTrip(t *testing.T) {
	for _, definition := range ItemSlotDefinitions {
		canonical, ok := CanonicalItemSlot(string(definition.Slot))
		if !ok || canonical != definition.Slot {
			t.Fatalf("CanonicalItemSlot(%q) = %q, %v", definition.Slot, canonical, ok)
		}
		if definition.Slot.Label() != definition.Label {
			t.Fatalf("%s label = %q, want %q", definition.Slot, definition.Slot.Label(), definition.Label)
		}
		if SlotFilterMask(definition.Slot) != definition.Mask {
			t.Fatalf("%s mask = %d, want %d", definition.Slot, SlotFilterMask(definition.Slot), definition.Mask)
		}
	}
}

func TestCanonicalItemSlotAcceptedAndRejectedValues(t *testing.T) {
	for _, value := range []string{"charm", " Ear ", "POWER SOURCE", "power_source", "ammo"} {
		if _, ok := CanonicalItemSlot(value); !ok {
			t.Fatalf("CanonicalItemSlot(%q) rejected", value)
		}
	}
	for _, value := range []string{"", "all", "left ear", "right ear", "left wrist", "right wrist", "left ring", "right ring", "unknown"} {
		if _, ok := CanonicalItemSlot(value); ok {
			t.Fatalf("CanonicalItemSlot(%q) accepted", value)
		}
	}
}

func TestSlotFilterMasksCollapsePairedSourceBits(t *testing.T) {
	cases := map[ItemSlot]uint64{
		ItemSlotEar:    18,
		ItemSlotWrist:  1536,
		ItemSlotFinger: 98304,
	}
	for slot, want := range cases {
		if got := SlotFilterMask(slot); got != want {
			t.Fatalf("SlotFilterMask(%s) = %d, want %d", slot, got, want)
		}
	}
}
