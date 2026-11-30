package service

import (
	"testing"

	"github.com/Panazule/guildbank/internal/domain"
)

func TestClassifyItemSourcePrecedence(t *testing.T) {
	tests := []struct {
		name       string
		tradeskill bool
		want       domain.ItemType
	}{
		{"Spider Silk", true, domain.ItemTypeTradeskill},
		{"Spell: Minor Healing", true, domain.ItemTypeTradeskill},
		{"Ancient: Lcea's Lament", false, domain.ItemTypeSpell},
		{"Ancient Burrower", false, domain.ItemTypeItem},
	}
	for _, tc := range tests {
		if got := ClassifyItem(tc.name, tc.tradeskill); got != tc.want {
			t.Fatalf("ClassifyItem(%q, %v) = %s, want %s", tc.name, tc.tradeskill, got, tc.want)
		}
	}
}
