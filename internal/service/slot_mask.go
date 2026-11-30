package service

import "github.com/Panazule/guildbank/internal/domain"

// SlotView is the presentation result for one stored slot mask. Labels are
// canonical and ordered; Known is false when the mask was never captured.
type SlotView struct {
	Labels []string
	Known  bool
}

// DecodeItemSlots returns the canonical slot values present in mask. Unknown
// high bits are preserved in the stored mask but are not displayed.
func DecodeItemSlots(mask uint64) []domain.ItemSlot {
	result := make([]domain.ItemSlot, 0, len(domain.ItemSlotDefinitions))
	for _, definition := range domain.ItemSlotDefinitions {
		if mask&definition.Mask != 0 {
			result = append(result, definition.Slot)
		}
	}
	return result
}

// SlotViewOf decodes one mask for a view model. A known zero mask yields an
// empty (non-nil) label slice so templates and JSON can distinguish "no slots"
// from "not captured" without inspecting the numeric mask.
func SlotViewOf(mask uint64, known bool) SlotView {
	view := SlotView{Labels: []string{}, Known: known}
	if !known {
		return view
	}
	for _, slot := range DecodeItemSlots(mask) {
		view.Labels = append(view.Labels, slot.Label())
	}
	return view
}
