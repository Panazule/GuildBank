package domain

import (
	"fmt"
	"math"
	"strings"
)

// ItemType is the inventory kind stored in GuildBankItems. The three values are
// the only values accepted by the MariaDB ENUM (Design.md L266-L374).
type ItemType string

const (
	ItemTypeItem       ItemType = "Item"
	ItemTypeSpell      ItemType = "Spell"
	ItemTypeTradeskill ItemType = "Tradeskill"
)

// UnresolvedEQUID is the documented placeholder identity for a manually added
// inventory row whose item could not be resolved against the Items source.
//
// It is the maximum value of GuildBankItems.EQUID (INT UNSIGNED), which is far
// above every real EverQuest item identifier, so it can never collide with
// source metadata. The owner approved it on 2026-11-26 as an AM-01 exception
// for manual entry only: imports always carry their real EQUID and existing
// rows are never rewritten. The value is server-assigned only — a client may
// never submit it — and MetadataMissingFg is set on such a row. While the
// placeholder is in place the stored Name is the authoritative identity.
const UnresolvedEQUID uint64 = math.MaxUint32

// IsUnresolvedEQUID reports whether the identifier is the unresolved-identity
// placeholder. A zero identifier (identity not supplied) is not unresolved.
func IsUnresolvedEQUID(equid uint64) bool { return equid == UnresolvedEQUID }

// ItemNameAmbiguousError reports that a supplied item name matched more than
// one metadata row. It is a validation failure that also carries the bounded
// candidate list so the API and the HTML form can offer a choice instead of
// guessing. It implements Unwrap so errors.Is(err, ErrValidation) holds.
type ItemNameAmbiguousError struct {
	Name       string
	Candidates []Item
}

func (e *ItemNameAmbiguousError) Error() string {
	if e == nil {
		return "item name is ambiguous"
	}
	ids := make([]string, 0, len(e.Candidates))
	for _, candidate := range e.Candidates {
		ids = append(ids, fmt.Sprintf("%d", candidate.EQUID))
	}
	return fmt.Sprintf("item name %q matches more than one item (EQUIDs %s)",
		e.Name, strings.Join(ids, ", "))
}

// Unwrap allows errors.Is(err, ErrValidation).
func (e *ItemNameAmbiguousError) Unwrap() error { return ErrValidation }

// Item is the application's logical view of the externally owned item
// metadata. The MariaDB repository maps the physical source columns to these
// fields; callers must not depend on the source names.
//
// D-01 makes EQUID the canonical key and Items.ID is the same value. ClassList
// and RaceList remain encoded masks until a decoder service converts them into
// the ClassString and RaceString stored in GuildBankItems.
type Item struct {
	EQUID      uint64
	Name       string
	ClassList  uint64
	RaceList   uint64
	Slots      uint64
	Tradeskill bool
}

// ItemSlot is one normalized equipment-slot vocabulary value. The source mask
// uses bit = 1 << source slot ID; the paired left/right source bits are
// collapsed into one filter value and one display label.
type ItemSlot string

const (
	ItemSlotCharm       ItemSlot = "charm"
	ItemSlotEar         ItemSlot = "ear"
	ItemSlotHead        ItemSlot = "head"
	ItemSlotFace        ItemSlot = "face"
	ItemSlotNeck        ItemSlot = "neck"
	ItemSlotShoulders   ItemSlot = "shoulders"
	ItemSlotArms        ItemSlot = "arms"
	ItemSlotBack        ItemSlot = "back"
	ItemSlotWrist       ItemSlot = "wrist"
	ItemSlotRange       ItemSlot = "range"
	ItemSlotHands       ItemSlot = "hands"
	ItemSlotPrimary     ItemSlot = "primary"
	ItemSlotSecondary   ItemSlot = "secondary"
	ItemSlotFinger      ItemSlot = "finger"
	ItemSlotChest       ItemSlot = "chest"
	ItemSlotLegs        ItemSlot = "legs"
	ItemSlotFeet        ItemSlot = "feet"
	ItemSlotWaist       ItemSlot = "waist"
	ItemSlotPowerSource ItemSlot = "power_source"
	ItemSlotAmmo        ItemSlot = "ammo"
)

// ItemSlotDefinition is one canonical display/filter entry. Ear, Wrist and
// Finger each carry the union of their two source bits, so both left/right
// variants decode to exactly one label.
type ItemSlotDefinition struct {
	Slot  ItemSlot
	Label string
	Mask  uint64
}

// ItemSlotDefinitions is the single source of truth for slot decoding,
// validation and SQL filter masks. Its order is the canonical display order.
var ItemSlotDefinitions = []ItemSlotDefinition{
	{ItemSlotCharm, "Charm", 1 << 0},
	{ItemSlotEar, "Ear", (1 << 1) | (1 << 4)},
	{ItemSlotHead, "Head", 1 << 2},
	{ItemSlotFace, "Face", 1 << 3},
	{ItemSlotNeck, "Neck", 1 << 5},
	{ItemSlotShoulders, "Shoulders", 1 << 6},
	{ItemSlotArms, "Arms", 1 << 7},
	{ItemSlotBack, "Back", 1 << 8},
	{ItemSlotWrist, "Wrist", (1 << 9) | (1 << 10)},
	{ItemSlotRange, "Range", 1 << 11},
	{ItemSlotHands, "Hands", 1 << 12},
	{ItemSlotPrimary, "Primary", 1 << 13},
	{ItemSlotSecondary, "Secondary", 1 << 14},
	{ItemSlotFinger, "Finger", (1 << 15) | (1 << 16)},
	{ItemSlotChest, "Chest", 1 << 17},
	{ItemSlotLegs, "Legs", 1 << 18},
	{ItemSlotFeet, "Feet", 1 << 19},
	{ItemSlotWaist, "Waist", 1 << 20},
	{ItemSlotPowerSource, "Power Source", 1 << 21},
	{ItemSlotAmmo, "Ammo", 1 << 22},
}

// Valid reports whether the value is a canonical slot filter value.
func (s ItemSlot) Valid() bool {
	_, ok := itemSlotDefinition(s)
	return ok
}

// Label returns the canonical visible label, or "" for an unknown value.
func (s ItemSlot) Label() string {
	definition, ok := itemSlotDefinition(s)
	if !ok {
		return ""
	}
	return definition.Label
}

// SlotFilterMask returns the normalized mask a filter tests. Ear/Wrist/Finger
// return their two-bit union; every other slot returns one bit.
func SlotFilterMask(slot ItemSlot) uint64 {
	definition, ok := itemSlotDefinition(slot)
	if !ok {
		return 0
	}
	return definition.Mask
}

// CanonicalItemSlot trims and validates a filter value. Matching is
// case-insensitive; "power source" is accepted as a tolerant spelling of the
// canonical "power_source". Raw left/right source names are not filter values.
func CanonicalItemSlot(value string) (ItemSlot, bool) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.ReplaceAll(normalized, " ", "_")
	if normalized == "" {
		return "", false
	}
	candidate := ItemSlot(normalized)
	if candidate.Valid() {
		return candidate, true
	}
	return "", false
}

func itemSlotDefinition(slot ItemSlot) (ItemSlotDefinition, bool) {
	for _, definition := range ItemSlotDefinitions {
		if definition.Slot == slot {
			return definition, true
		}
	}
	return ItemSlotDefinition{}, false
}

// ItemReference is the minimum imported item identity needed to resolve
// metadata. Name is the imported snapshot and is used only when EQUID is
// absent from Items (D-08, AM-01/AM-02).
type ItemReference struct {
	EQUID uint64
	Name  string
}
