package web

import (
	"strings"
	"testing"
)

// TestRequestFormUXRoundOne pins the two request-page changes: the redundant
// quantity range is gone and the note field is labelled above a doubled box.
func TestRequestFormUXRoundOne(t *testing.T) {
	form := readEmbedded(t, "templates/request_form.html")
	if strings.Contains(form, "1–{{.Item.Quantity}}") {
		t.Fatal("the redundant quantity range hint is still rendered")
	}
	if !strings.Contains(form, `rows="8"`) {
		t.Fatal("the note textarea is not twice its former default height")
	}
	label := strings.Index(form, "Note (optional)")
	area := strings.Index(form, `<textarea name="note"`)
	if label < 0 || area < 0 || label > area {
		t.Fatal("the note label is not before the textarea")
	}
}

// TestRequestQueueRequesterAndFilterLayout pins the combined requester label
// and the deliberate two-line actionable filter.
func TestRequestQueueRequesterAndFilterLayout(t *testing.T) {
	queue := readEmbedded(t, "templates/admin_requests.html")
	for _, want := range []string{
		`{{.Character}}{{if and (eq .RequesterKind "Member") .RequesterName}} ({{.RequesterName}}){{end}}`,
		"Only actionable<br>(on hand ≥ 1)",
	} {
		if !strings.Contains(queue, want) {
			t.Fatalf("admin request queue is missing %q", want)
		}
	}
}

// TestAdminInventoryUsesTooltippedIconActions pins the compact action column.
// The screen-reader labels keep every action's name available to assistive
// technology and to existing text-based checks.
func TestAdminInventoryUsesTooltippedIconActions(t *testing.T) {
	list := readEmbedded(t, "templates/admin_inventory.html")
	for _, want := range []string{
		`class="action-links"`, `class="action-link"`, `class="sr-only">Edit</span>`,
		`title="Edit"`, `title="History"`, `title="Movements"`, `title="Issue"`,
		`title="Remove"`, `title="Restore"`, `title="Return"`,
		`{{template "actionIconEdit"}}`, `{{template "actionIconRemove"}}`,
	} {
		if !strings.Contains(list, want) {
			t.Fatalf("admin inventory action column is missing %q", want)
		}
	}
}

// TestImportReviewUXRoundOne pins the removed location copy and the compact
// grouped button layout. Every script hook keeps its original id.
func TestImportReviewUXRoundOne(t *testing.T) {
	detail := readEmbedded(t, "templates/import_detail.html")
	for _, forbidden := range []string{
		"The selector is built from normalized", "Default selection: container rows",
	} {
		if strings.Contains(detail, forbidden) {
			t.Fatalf("the location helper copy is still present: %q", forbidden)
		}
	}
	for _, want := range []string{
		`class="location-actions"`, `class="action-group"`, `class="button-group"`,
		`class="action-group-label">Locations`, `class="action-group-label">Scope`,
		`id="check-all-locations"`, `id="uncheck-all-locations"`, `id="select-all"`,
		`id="clear-all"`, `id="reset-defaults"`,
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("import location actions are missing %q", want)
		}
	}
}

// TestRaceAbbreviationTooltipAndAccountSpacing pins the remaining template
// changes that have no Go view model.
func TestRaceAbbreviationTooltipAndAccountSpacing(t *testing.T) {
	list := readEmbedded(t, "templates/inventory_list.html")
	if !strings.Contains(list, `{{if .RaceTitle}} title="{{.RaceTitle}}"{{end}}`) {
		t.Fatal("the race abbreviation has no full-name tooltip")
	}
	accounts := readEmbedded(t, "templates/admin_users.html")
	if !strings.Contains(accounts, `class="wizard-actions account-actions"`) {
		t.Fatal("the Create account action has no spacing hook")
	}
}

// TestDiscordPrimaryLoginPages pins the split login flow: Discord owns the
// landing page, while the credential fields moved to their own page.
func TestDiscordPrimaryLoginPages(t *testing.T) {
	login := readEmbedded(t, "templates/login.html")
	if strings.Contains(login, `action="/api/v1/auth/login"`) {
		t.Fatal("the primary login page still contains the password form")
	}
	for _, want := range []string{
		`class="link primary auth-primary"`, `href="/login/password`,
		`href="/auth/discord`, "Discord is the preferred way to sign in",
		`href="/register"`,
	} {
		if !strings.Contains(login, want) {
			t.Fatalf("login.html is missing %q", want)
		}
	}

	password := readEmbedded(t, "templates/login_password.html")
	for _, want := range []string{
		`action="/api/v1/auth/login"`, `name="UserName"`, `name="Password"`,
		`name="next"`, `href="/login`,
	} {
		if !strings.Contains(password, want) {
			t.Fatalf("login_password.html is missing %q", want)
		}
	}

	css, err := Static.ReadFile("static/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	for _, want := range []string{".auth-primary", "width: 100%", ".auth-alternate", ".auth-divider"} {
		if !strings.Contains(string(css), want) {
			t.Fatalf("app.css is missing %q", want)
		}
	}
}

// TestUXRoundOneCSS pins the shared styles introduced by the review.
func TestUXRoundOneCSS(t *testing.T) {
	body, err := Static.ReadFile("static/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	css := string(body)
	for _, want := range []string{
		"textarea {", "resize: vertical", ".action-link", ".action-icon-svg",
		"position: sticky", ".account-actions", ".location-actions",
		".action-group-label", ".button-group", ".checkbox-row span",
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css is missing %q", want)
		}
	}
}

// TestAdministrationAndImportWordingNamesTheOfficerTask pins the officer-facing
// copy on the two administrative entry pages. The import page answers "which
// file do I upload?" by naming the in-game command that produces it and states
// the default selection an officer will actually see, instead of explaining
// location normalization; the Administration landing page no longer describes
// the navigation architecture.
func TestAdministrationAndImportWordingNamesTheOfficerTask(t *testing.T) {
	imports := readEmbedded(t, "templates/imports.html")
	for _, want := range []string{
		"/outputfile inventory",
		"InventoryExport.txt",
		"is the recommended import format",
		"start selected",
	} {
		if !strings.Contains(imports, want) {
			t.Fatalf("imports page is missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"LocationGroup", "LocationRaw", "normalized", "traceability",
		"Every accepted row starts selected",
	} {
		if strings.Contains(imports, forbidden) {
			t.Fatalf("imports page still carries implementation wording %q", forbidden)
		}
	}

	admin := readEmbedded(t, "templates/admin_home.html")
	for _, forbidden := range []string{
		"Every officer and administrator workflow in one place",
		"Member actions stay in the main navigation",
	} {
		if strings.Contains(admin, forbidden) {
			t.Fatalf("administration landing page still contains %q", forbidden)
		}
	}
	if !strings.Contains(admin, `href="/my/requests"`) {
		t.Fatal("the administration page lost its pointer to My requests")
	}
}
