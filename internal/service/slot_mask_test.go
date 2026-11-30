package service

import (
	"reflect"
	"testing"

	"github.com/Panazule/guildbank/internal/domain"
)

func TestDecodeItemSlotsApprovedVectors(t *testing.T) {
	tests := []struct {
		mask uint64
		want []string
	}{
		{0, nil},
		{1, []string{"Charm"}},
		{18, []string{"Ear"}},
		{1536, []string{"Wrist"}},
		{98304, []string{"Finger"}},
		{24576, []string{"Primary", "Secondary"}},
		{8388607, []string{
			"Charm", "Ear", "Head", "Face", "Neck", "Shoulders", "Arms", "Back",
			"Wrist", "Range", "Hands", "Primary", "Secondary", "Finger", "Chest",
			"Legs", "Feet", "Waist", "Power Source", "Ammo",
		}},
	}
	for _, tc := range tests {
		slots := DecodeItemSlots(tc.mask)
		got := make([]string, 0, len(slots))
		for _, slot := range slots {
			got = append(got, slot.Label())
		}
		if tc.want == nil {
			if len(got) != 0 {
				t.Fatalf("mask %d = %v, want none", tc.mask, got)
			}
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("mask %d = %v, want %v", tc.mask, got, tc.want)
		}
	}
}

func TestDecodeItemSlotsIgnoresUndefinedHighBits(t *testing.T) {
	got := DecodeItemSlots(1 | (1 << 40))
	if len(got) != 1 || got[0] != domain.ItemSlotCharm {
		t.Fatalf("slots = %v, want only Charm", got)
	}
}

func TestSlotViewOfDistinguishesKnownZeroFromUnknown(t *testing.T) {
	knownZero := SlotViewOf(0, true)
	if !knownZero.Known || knownZero.Labels == nil || len(knownZero.Labels) != 0 {
		t.Fatalf("known zero = %+v, want known empty labels", knownZero)
	}
	unknown := SlotViewOf(0, false)
	if unknown.Known || unknown.Labels == nil || len(unknown.Labels) != 0 {
		t.Fatalf("unknown = %+v, want unknown empty labels", unknown)
	}
}
