package mariadb

import (
	"strings"
	"testing"
)

// TestMigration0009InventoryClassificationIsSchemaOnly pins the approved
// additive migration. There is no historical backfill: this test fails if the
// file ever gains a data-conversion statement, an AFTER clause or a destructive
// operation.
func TestMigration0009InventoryClassificationIsSchemaOnly(t *testing.T) {
	body, err := migrationFiles.ReadFile("migrations/0009_inventory_classification.sql")
	if err != nil {
		t.Fatalf("read 0009: %v", err)
	}
	text := string(body)
	code := &strings.Builder{}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		code.WriteString(line)
		code.WriteByte('\n')
	}
	sqlCode := code.String()
	if got := strings.Count(sqlCode, "ALTER TABLE"); got != 3 {
		t.Fatalf("0009 ALTER TABLE count = %d, want 3", got)
	}
	for _, required := range []string{
		"ALTER TABLE ImportList",
		"ALTER TABLE GuildBankItems",
		"MODIFY COLUMN ItemType ENUM('Item','Spell','Tradeskill') NOT NULL",
		"ADD COLUMN SlotsMask INT UNSIGNED NULL",
	} {
		if !strings.Contains(sqlCode, required) {
			t.Fatalf("0009 is missing %q", required)
		}
	}
	for _, forbidden := range []string{
		"UPDATE ", "DELETE ", "INSERT ", "DROP ", "TRUNCATE ", "AFTER ",
		"DELIMITER", "TRIGGER", "PROCEDURE", "CREATE FUNCTION",
	} {
		if strings.Contains(strings.ToUpper(sqlCode), forbidden) {
			t.Fatalf("0009 must not contain %s", forbidden)
		}
	}
}
