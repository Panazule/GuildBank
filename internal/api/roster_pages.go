package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/service"
)

// rosterPageHandler serves the Officer/Administrator OpenDKP character list. It
// reads only the cached SQLite roster: page loads never call OpenDKP and never
// trigger a refresh. The refresh button reuses the same service action (and the
// same authorization and CSRF middleware) as the Settings page.
type rosterPageHandler struct {
	roster *service.RosterService
	views  *views
	logger *slog.Logger
}

func (h *rosterPageHandler) page(c *gin.Context) {
	ctx := c.Request.Context()
	characters, err := h.roster.Characters(ctx)
	if err != nil {
		h.pageError(c, err)
		return
	}
	// Diagnostics are advisory: a settings or sync-row read failure must not
	// hide the cached rows the officer came to inspect.
	status, err := h.roster.Status(ctx)
	if err != nil {
		h.logger.Error("opendkp roster status read failed",
			"request_id", GetRequestID(c), "error", err)
		status = service.RosterStatus{}
	}

	search := strings.TrimSpace(c.Query("q"))
	claim := rosterClaimFilter(c.Query("claim"))
	discord := rosterDiscordFilter(c.Query("discord"))
	sortKey := rosterSortFilter(c.Query("sort"))
	direction := rosterDirectionFilter(c.Query("dir"))

	filtered := filterRosterCharacters(characters, search, claim, discord)
	sortRosterCharacters(filtered, sortKey, direction)

	claimed := 0
	for _, character := range characters {
		if character.AccountName != "" {
			claimed++
		}
	}
	rows := make([]rosterCharacterView, 0, len(filtered))
	for _, character := range filtered {
		rows = append(rows, rosterCharacterViewOf(character))
	}

	h.views.openDkpCharacters(c, http.StatusOK, openDkpCharactersPageData{
		pageData: pageData{
			Title: "OpenDKP Character List", CSRF: CSRF(c), User: currentUserPointer(c),
			Notice: rosterPageNotice(c.Query("opendkp")),
		},
		Characters:       rows,
		Search:           search,
		ClaimStatus:      claim,
		DiscordStatus:    discord,
		Sort:             sortKey,
		Direction:        direction,
		ClaimOptions:     rosterClaimOptions(claim),
		DiscordOptions:   rosterDiscordOptions(discord),
		SortOptions:      rosterSortOptions(sortKey),
		DirectionOptions: rosterDirectionOptions(direction),
		Cached:           len(characters),
		Claimed:          claimed,
		Unclaimed:        len(characters) - claimed,
		Shown:            len(rows),
		LastSuccessText:  rosterTimeText(status.LastSuccess),
		Enabled:          status.Enabled,
		Configured:       status.Configured,
	})
}

// refresh reuses the Settings refresh action and returns to this page with one
// bounded outcome code. It writes no audit row, exactly like the Settings button.
func (h *rosterPageHandler) refresh(c *gin.Context) {
	outcome := refreshRosterOutcome(c, h.roster, h.logger)
	if outcome == "" {
		return
	}
	c.Redirect(http.StatusSeeOther, "/admin/opendkp/characters?opendkp="+outcome)
}

func (h *rosterPageHandler) pageError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, domain.ErrUnavailable):
		h.views.errorPage(c, http.StatusServiceUnavailable,
			"The OpenDKP character list is unavailable. Please try again once the application database is ready.")
	default:
		h.logger.Error("opendkp character page failed",
			"request_id", GetRequestID(c), "error", err)
		h.views.errorPage(c, http.StatusInternalServerError, "The OpenDKP character list could not be loaded.")
	}
}

func rosterCharacterViewOf(character domain.RosterCharacter) rosterCharacterView {
	view := rosterCharacterView{
		Name:            character.Name,
		AccountName:     character.AccountName,
		DiscordLinked:   character.DiscordLinked,
		DiscordUserName: character.DiscordUserName,
	}
	if character.ClassName != nil {
		view.ClassName = *character.ClassName
	}
	if character.Level != nil {
		view.LevelText = strconv.Itoa(*character.Level)
	}
	if character.RankLabel != nil {
		view.RankLabel = *character.RankLabel
	}
	return view
}

func rosterPageNotice(code string) string {
	switch code {
	case "refreshed":
		return "OpenDKP roster refreshed."
	case "failed":
		return "OpenDKP roster refresh failed. See the last successful sync and error code below."
	case "busy":
		return "A refresh is already running or just ran. Try again in a minute."
	}
	return ""
}

// rosterClaimFilter normalizes the claim-status filter. An unknown value is
// "all", so a hand-edited query string can only widen a read the caller is
// already authorized to perform.
func rosterClaimFilter(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "claimed", "unclaimed":
		return strings.ToLower(strings.TrimSpace(value))
	}
	return "all"
}

func rosterDiscordFilter(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "linked", "not-linked":
		return strings.ToLower(strings.TrimSpace(value))
	}
	return "all"
}

func rosterSortFilter(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "name", "account", "discord", "class", "level", "rank":
		return strings.ToLower(strings.TrimSpace(value))
	}
	return "name"
}

func rosterDirectionFilter(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), "desc") {
		return "desc"
	}
	return "asc"
}

func filterRosterCharacters(characters []domain.RosterCharacter, search, claim, discord string) []domain.RosterCharacter {
	needle := strings.ToLower(search)
	out := make([]domain.RosterCharacter, 0, len(characters))
	for _, character := range characters {
		if needle != "" &&
			!strings.Contains(strings.ToLower(character.Name), needle) &&
			!strings.Contains(strings.ToLower(character.AccountName), needle) &&
			!strings.Contains(strings.ToLower(character.DiscordUserName), needle) {
			continue
		}
		switch claim {
		case "claimed":
			if character.AccountName == "" {
				continue
			}
		case "unclaimed":
			if character.AccountName != "" {
				continue
			}
		}
		switch discord {
		case "linked":
			if !character.DiscordLinked {
				continue
			}
		case "not-linked":
			if character.DiscordLinked {
				continue
			}
		}
		out = append(out, character)
	}
	return out
}

func sortRosterCharacters(characters []domain.RosterCharacter, key, direction string) {
	descending := direction == "desc"
	sort.SliceStable(characters, func(i, j int) bool {
		left, right := rosterSortValue(characters[i], key), rosterSortValue(characters[j], key)
		if left == right {
			// Character name is the stable tie-breaker in both directions, so
			// equal accounts or levels keep a predictable order.
			return strings.ToLower(characters[i].Name) < strings.ToLower(characters[j].Name)
		}
		if descending {
			return left > right
		}
		return left < right
	})
}

// rosterSortValue returns a case-folded string for text columns and a
// zero-padded level so lexical comparison matches numeric order.
func rosterSortValue(character domain.RosterCharacter, key string) string {
	switch key {
	case "account":
		return strings.ToLower(character.AccountName)
	case "discord":
		if character.DiscordLinked {
			return strings.ToLower(character.DiscordUserName)
		}
		return ""
	case "class":
		if character.ClassName != nil {
			return strings.ToLower(*character.ClassName)
		}
		return ""
	case "level":
		if character.Level != nil {
			return fmt.Sprintf("%08d", *character.Level)
		}
		return ""
	case "rank":
		if character.RankLabel != nil {
			return strings.ToLower(*character.RankLabel)
		}
		return ""
	default:
		return strings.ToLower(character.Name)
	}
}

func rosterClaimOptions(selected string) []inventorySelectOption {
	return selectOptionsWithSelected([]inventorySelectOption{
		{Value: "all", Label: "All"},
		{Value: "claimed", Label: "Claimed"},
		{Value: "unclaimed", Label: "Unclaimed"},
	}, selected)
}

func rosterDiscordOptions(selected string) []inventorySelectOption {
	return selectOptionsWithSelected([]inventorySelectOption{
		{Value: "all", Label: "All"},
		{Value: "linked", Label: "Linked"},
		{Value: "not-linked", Label: "Not Linked"},
	}, selected)
}

func rosterSortOptions(selected string) []inventorySelectOption {
	return selectOptionsWithSelected([]inventorySelectOption{
		{Value: "name", Label: "Character name"},
		{Value: "account", Label: "GuildBank account"},
		{Value: "discord", Label: "Discord username"},
		{Value: "class", Label: "Class"},
		{Value: "level", Label: "Level"},
		{Value: "rank", Label: "Rank"},
	}, selected)
}

func rosterDirectionOptions(selected string) []inventorySelectOption {
	return selectOptionsWithSelected([]inventorySelectOption{
		{Value: "asc", Label: "Ascending"},
		{Value: "desc", Label: "Descending"},
	}, selected)
}

func selectOptionsWithSelected(options []inventorySelectOption, selected string) []inventorySelectOption {
	for i := range options {
		options[i].Selected = options[i].Value == selected
	}
	return options
}
