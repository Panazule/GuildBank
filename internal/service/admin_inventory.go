package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/Panazule/guildbank/internal/domain"
)

const (
	// AdminMaxSearchRunes, AdminMaxNameRunes and AdminMaxLocationRunes reuse
	// the documented import/public bounds.
	AdminMaxSearchRunes   = PublicInventoryMaxSearchRunes
	AdminMaxNameRunes     = ImportMaxName
	AdminMaxLocationRunes = ImportMaxLocation
	AdminMaxGivenToRunes  = 128
	// AdminMaxNoteRunes bounds the free-text note on a movement.
	AdminMaxNoteRunes = 255
	// AdminMaxItemQuantity is the per-record quantity cap for an ordinary item.
	// A single manual create writes one row, so this bounds one value rather
	// than the number of inserted rows.
	AdminMaxItemQuantity = ImportMaxRows
	// AdminMaxSpellQuantity is the uint32 storage ceiling.
	AdminMaxSpellQuantity = math.MaxUint32
	AdminMaxPageSize      = 200
	AdminDefaultPageSize  = 50
	AdminMaxPage          = 10000
	// AdminMaxBulkRemove caps one page-local bulk removal. The admin list page
	// size is at most 200, so a bulk action can never span more than one page.
	AdminMaxBulkRemove = 200
	// AdminAuditMaxPageSize caps the audit viewer page size.
	AdminAuditMaxPageSize = 200
)

// New warning codes for manual inventory writes. The existing
// ItemWarningMetadataMissing is reused unchanged.
const (
	ItemWarningLocationUnrecognized      = "location_unrecognized"
	ItemWarningDuplicateSpellTarget      = "duplicate_spell_target"
	ItemWarningDuplicateTradeskillTarget = "duplicate_tradeskill_target"
	// ItemWarningNameMismatch is the non-fatal advisory raised when a manual
	// create supplies a name that differs from the resolved metadata name. The
	// metadata name is still stored; the warning only explains which name won.
	ItemWarningNameMismatch = "name_metadata_mismatch"
	// ItemWarningIdentityUnresolved is raised when the entered name matched no
	// source metadata and the row therefore stores the documented placeholder
	// EQUID. The entered name is the authoritative identity until a formal
	// identity-repair workflow exists (owner decision 2026-11-26).
	ItemWarningIdentityUnresolved = "item_identity_unresolved"
)

// OfficerAuditEventTypes is the closed allowlist for Officers: inventory,
// import and request history. User administration events are excluded because
// account management is Administrator work (P1 Q2 / P2 hard gate).
var OfficerAuditEventTypes = []string{
	"ITEM_CREATED", "ITEM_UPDATED", "ITEM_REMOVED", "IMPORT_CREATED", "IMPORT_COMMITTED",
	"ITEM_ISSUED", "ITEM_RETURNED", "ITEM_RECEIVED", "ITEM_WRITTEN_OFF",
	"ITEM_MOVED", "ITEM_MERGED",
	// Request lifecycle: creation and cancellation by the requester, plus the
	// two officer decision events. These are Officer work because a request
	// decision issues or refuses inventory.
	"REQUEST_CREATED", "REQUEST_CANCELLED", "REQUEST_COMPLETED", "REQUEST_DENIED",
	// Discord notification lifecycle (DN-001 §9.1). Six events: queueing,
	// delivery, terminal failure, skipping, manual requeue and the best-effort
	// enqueue failure. Message bodies never enter audit.
	"NOTIFICATION_QUEUED", "NOTIFICATION_SENT", "NOTIFICATION_FAILED",
	"NOTIFICATION_SKIPPED", "NOTIFICATION_REQUEUED", "NOTIFICATION_ENQUEUE_FAILED",
}

// UserAuditEventTypes are the account-administration and profile events. They
// are written best-effort after the SQLite commit and are visible to
// Administrators only.
var UserAuditEventTypes = []string{
	"USER_CREATED", "USER_ROLE_CHANGED", "USER_DISABLED", "USER_ENABLED",
	"USER_PASSWORD_RESET", "USER_PASSWORD_CHANGED", "USER_PASSWORD_SET", "USER_DELETED",
	"CHARACTER_ADDED", "CHARACTER_REMOVED",
	"DISCORD_LINKED", "DISCORD_UNLINKED", "DISCORD_LOGIN",
}

// AdminAuditEventTypes is the complete closed allowlist for the audit viewer.
var AdminAuditEventTypes = append(append([]string{}, OfficerAuditEventTypes...), UserAuditEventTypes...)

// AuditEventTypesFor returns the event scope for a role. A nil scope means
// unrestricted, which only Administrators receive.
func AuditEventTypesFor(role domain.Role) []string {
	if role.AtLeast(domain.RoleAdmin) {
		return nil
	}
	return OfficerAuditEventTypes
}

// AdminStore is the narrow repository surface used by the administrative
// service. It exposes reads and one write transaction factory; no raw SQL type
// crosses the boundary.
type AdminStore interface {
	Ready() bool
	ListAdminInventory(ctx context.Context, filter domain.AdminInventoryFilter) (domain.AdminInventoryPage, error)
	GetAdminInventory(ctx context.Context, id int64) (domain.AdminInventoryItem, error)
	ListLocationGroups(ctx context.Context) ([]string, error)
	SumActiveQuantity(ctx context.Context, filter domain.AdminInventoryFilter) (uint64, error)
	ListMovements(ctx context.Context, filter domain.MovementFilter) (domain.MovementPage, error)
	GetMovement(ctx context.Context, movementID int64) (domain.InventoryMovement, error)
	GetMovementOutstanding(ctx context.Context, movementID int64) (uint32, error)
	LookupStackability(ctx context.Context, equids []uint64) (map[uint64]domain.Stackability, error)
	BeginAdminWrite(ctx context.Context) (AdminWriteTx, error)
	ListAudit(ctx context.Context, filter domain.AuditFilter) (domain.AuditPage, error)
	GetAudit(ctx context.Context, id int64) (domain.AuditEntry, error)
	// Request workflow reads: the officer queue, the member's own list, the
	// pending-budget check and the duplicate guard all read through here.
	GetRequest(ctx context.Context, requestID int64) (domain.InventoryRequest, error)
	RequestByIdempotencyKey(ctx context.Context, key string) (domain.InventoryRequest, error)
	ListRequests(ctx context.Context, filter domain.RequestFilter) (domain.RequestPage, error)
	CountPendingRequests(ctx context.Context, requesterUserID int64) (int, error)
	PendingRequestForCharacter(ctx context.Context, guildBankItemID int64, characterName string) (int64, error)
	PendingCharactersForLot(ctx context.Context, guildBankItemID, requesterUserID int64) ([]string, error)
	PendingRequestsForLot(ctx context.Context, guildBankItemID int64, limit int) ([]domain.InventoryRequest, error)
}

// AdminWriteTx is the transaction-bound write surface. The repository
// implementation owns the advisory lock, the connection and the transaction.
type AdminWriteTx interface {
	LockInventory(ctx context.Context, id int64) (domain.AdminInventoryItem, error)
	FindActiveMergeTargets(ctx context.Context, itemType domain.ItemType, equid uint64) ([]domain.AdminInventoryItem, error)
	InsertInventory(ctx context.Context, rows []domain.GuildBankItem) ([]int64, error)
	AddMergeQuantity(ctx context.Context, id int64, itemType domain.ItemType, qty uint32, at time.Time, actor domain.Actor) error
	UpdateInventory(ctx context.Context, in domain.AdminUpdateRow) error
	SetDeleted(ctx context.Context, id int64, deleted bool, at time.Time, actor domain.Actor) error
	InsertMovement(ctx context.Context, movement domain.InventoryMovement) (int64, error)
	// LockMovementOutstanding locks one ISSUE movement and returns it with its
	// outstanding quantity, so a movement-targeted return validates against the
	// same snapshot it will decrement.
	LockMovementOutstanding(ctx context.Context, movementID int64) (domain.InventoryMovement, uint32, error)
	// EarliestOutstandingIssue attributes a lot-level return to the earliest
	// outstanding ISSUE movement on the lot (FIFO), or 0 when none exists.
	EarliestOutstandingIssue(ctx context.Context, lotID int64) (int64, error)
	// Request lifecycle writes. Approval locks the request first and the lot
	// second, inserts the ISSUE movement, then completes the request, all in
	// one transaction; denial and cancellation only move the status.
	LockRequest(ctx context.Context, requestID int64) (domain.InventoryRequest, error)
	InsertRequest(ctx context.Context, in domain.CreateRequestInput) (int64, error)
	CompleteRequest(ctx context.Context, p domain.CompleteRequestParams) error
	DecideRequest(ctx context.Context, p domain.DecideRequestParams) error
	InsertAudit(ctx context.Context, entry domain.AuditEntry) error
	Commit() error
	Rollback() error
}

// AdminMetadataResolver resolves item metadata for manual creation.
type AdminMetadataResolver interface {
	Resolve(ctx context.Context, ref domain.ItemReference) (ItemMetadata, error)
}

// AdminWriteResult is the outcome of one create/update/remove/restore.
type AdminWriteResult struct {
	Item         domain.AdminInventoryItem
	CreatedIDs   []int64
	CreatedCount int
	Warnings     []ItemWarning
	Changed      bool
	// FieldsChanged reports whether editable fields changed. It distinguishes
	// "saved and removed" from "removed with no edits" for the notice text.
	FieldsChanged bool
	// Movement is the ledger row written by this operation. It is nil when the
	// operation does not write a movement (for example a plain field update).
	Movement *domain.InventoryMovement
}

// AdminInventoryService owns administrative filter validation, lifecycle date
// derivation, location normalization and the single audit row per write.
type AdminInventoryService struct {
	store     AdminStore
	settings  InventorySettingsReader
	metadata  AdminMetadataResolver
	itemNames *ItemNameResolver
	now       func() time.Time
	logger    *slog.Logger
	// notifications is the best-effort post-commit enqueue point. It is nil in
	// degraded configurations and in tests that do not exercise notifications,
	// which keeps every decision path working exactly as before.
	notifications *NotificationService
}

// NewAdminInventoryService wires the administrative inventory path. A nil store
// produces a degraded service whose Ready() is false. A nil itemNames resolver
// disables name-first creation: an omitted EQUID then fails with a validation
// error instead of guessing.
func NewAdminInventoryService(store AdminStore, settings InventorySettingsReader,
	metadata AdminMetadataResolver, itemNames *ItemNameResolver,
	now func() time.Time, logger *slog.Logger) *AdminInventoryService {
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &AdminInventoryService{
		store: store, settings: settings, metadata: metadata, itemNames: itemNames,
		now: now, logger: logger,
	}
}

// Ready reports whether the guild store is available.
func (s *AdminInventoryService) Ready() bool {
	return s != nil && s.store != nil && s.store.Ready()
}

// AttachNotifications wires the best-effort post-commit notification enqueue.
// It is a setter rather than a constructor argument so the existing inventory
// constructors, and every test that builds one, keep their contract. A nil
// service simply means no notification is attempted.
func (s *AdminInventoryService) AttachNotifications(notifications *NotificationService) {
	if s == nil {
		return
	}
	s.notifications = notifications
}

// enqueueDecisionNotification attempts the notification for a decision that has
// already committed. It never returns an error, never rolls anything back and
// never changes the officer's outcome (design §4.5, §6.1).
func (s *AdminInventoryService) enqueueDecisionNotification(ctx context.Context,
	request domain.InventoryRequest, approved bool, issued uint32, officerNote string,
	actor domain.Actor, correlationID, sourceIP string, decidedAt time.Time) {
	if s == nil || s.notifications == nil {
		return
	}
	decided := request
	decided.DecidedAt = &decidedAt
	decided.DecisionNote = officerNote
	if approved {
		decided.Status = domain.RequestCompleted
		decided.IssuedQuantity = &issued
	} else {
		decided.Status = domain.RequestDenied
	}
	s.notifications.EnqueueRequestDecision(ctx, RequestDecisionNotification{
		Request: decided, Approved: approved, IssuedQuantity: issued,
		OfficerNote: officerNote, Actor: actor, CorrelationID: correlationID, SourceIP: sourceIP,
	})
}

// ResolveItemName returns the exact-name lookup used by the name-first create
// form. It runs the same resolution the create path runs, so the officer-facing
// hint and the stored identity cannot disagree.
func (s *AdminInventoryService) ResolveItemName(ctx context.Context, name string) (ItemNameResolution, error) {
	if err := s.requireReady(); err != nil {
		return ItemNameResolution{}, err
	}
	if s.itemNames == nil {
		return ItemNameResolution{}, domain.ErrUnavailable
	}
	return s.itemNames.Resolve(ctx, name)
}

func (s *AdminInventoryService) requireReady() error {
	if !s.Ready() {
		return domain.ErrUnavailable
	}
	return nil
}

// List validates the admin filter, reads one snapshot and maps the page.
func (s *AdminInventoryService) List(ctx context.Context, filter domain.AdminInventoryFilter) (domain.AdminInventoryPage, error) {
	if err := s.requireReady(); err != nil {
		return domain.AdminInventoryPage{}, err
	}
	normalized, err := NormalizeAdminInventoryFilter(filter)
	if err != nil {
		return domain.AdminInventoryPage{}, err
	}
	return s.store.ListAdminInventory(ctx, normalized)
}

// Get reads one administrative record, including a removed row.
func (s *AdminInventoryService) Get(ctx context.Context, id int64) (domain.AdminInventoryItem, error) {
	if err := s.requireReady(); err != nil {
		return domain.AdminInventoryItem{}, err
	}
	if id <= 0 {
		return domain.AdminInventoryItem{}, domain.ErrNotFound
	}
	return s.store.GetAdminInventory(ctx, id)
}

// LocationGroups returns the selector values that exist in the store.
func (s *AdminInventoryService) LocationGroups(ctx context.Context) ([]string, error) {
	if err := s.requireReady(); err != nil {
		return nil, err
	}
	return s.store.ListLocationGroups(ctx)
}

// NormalizeAdminInventoryFilter trims and validates every admin list field so
// the HTML and JSON paths share one contract.
func NormalizeAdminInventoryFilter(filter domain.AdminInventoryFilter) (domain.AdminInventoryFilter, error) {
	fields := make(map[string]string)

	filter.Search = strings.TrimSpace(filter.Search)
	if len([]rune(filter.Search)) > AdminMaxSearchRunes {
		fields["q"] = fmt.Sprintf("q must be at most %d characters", AdminMaxSearchRunes)
	}
	filter.GivenTo = strings.TrimSpace(filter.GivenTo)
	if len([]rune(filter.GivenTo)) > AdminMaxGivenToRunes {
		fields["givenTo"] = fmt.Sprintf("givenTo must be at most %d characters", AdminMaxGivenToRunes)
	}
	filter.LocationGroup = strings.TrimSpace(filter.LocationGroup)
	if len([]rune(filter.LocationGroup)) > 64 {
		fields["locationGroup"] = "locationGroup must be at most 64 characters"
	}
	if filter.ID < 0 {
		fields["id"] = "id must be a positive integer"
	}

	switch filter.Metadata {
	case "", domain.AdminMetadataAny:
		filter.Metadata = domain.AdminMetadataAny
	case domain.AdminMetadataMissing, domain.AdminMetadataPresent:
	default:
		fields["metadata"] = "metadata must be any, missing or present"
	}

	itemType := strings.TrimSpace(string(filter.ItemType))
	switch {
	case itemType == "" || strings.EqualFold(itemType, "all"):
		filter.ItemType = ""
	case strings.EqualFold(itemType, string(domain.ItemTypeItem)):
		filter.ItemType = domain.ItemTypeItem
	case strings.EqualFold(itemType, string(domain.ItemTypeSpell)):
		filter.ItemType = domain.ItemTypeSpell
	case strings.EqualFold(itemType, string(domain.ItemTypeTradeskill)):
		filter.ItemType = domain.ItemTypeTradeskill
	default:
		fields["itemType"] = "itemType must be Item, Spell, Tradeskill or all"
	}

	slot := strings.TrimSpace(string(filter.Slot))
	switch {
	case slot == "" || strings.EqualFold(slot, "all"):
		filter.Slot = ""
	default:
		canonical, ok := domain.CanonicalItemSlot(slot)
		if !ok {
			fields["slot"] = "slot must be a defined equipment slot or all"
		}
		filter.Slot = canonical
	}

	switch filter.Status {
	case "":
		filter.Status = domain.AdminStatusActive
	case domain.AdminStatusActive, domain.AdminStatusIssued, domain.AdminStatusRemoved, domain.AdminStatusAll:
	default:
		fields["status"] = "status must be active, issued, removed or all"
	}

	if filter.Sort == "" {
		filter.Sort = domain.AdminSortModifiedNewest
	}
	if !filter.Sort.Valid() {
		fields["sort"] = "sort must be one of the approved values"
	}
	if filter.Page < 1 || filter.Page > AdminMaxPage {
		fields["page"] = fmt.Sprintf("page must be between 1 and %d", AdminMaxPage)
	}
	if filter.PageSize < 1 || filter.PageSize > AdminMaxPageSize {
		fields["pageSize"] = fmt.Sprintf("pageSize must be between 1 and %d", AdminMaxPageSize)
	}
	if len(fields) > 0 {
		return domain.AdminInventoryFilter{}, &domain.ValidationError{Fields: fields}
	}
	return filter, nil
}

// adminText trims one free-text value and validates rune length and control
// characters. It records a field error rather than returning early so the
// caller can report every invalid field at once.
func adminText(field, value string, maxRunes int, required bool, fields map[string]string) string {
	trimmed := strings.TrimSpace(value)
	if required && trimmed == "" {
		fields[field] = field + " is required"
		return trimmed
	}
	if len([]rune(trimmed)) > maxRunes {
		fields[field] = fmt.Sprintf("%s must be at most %d characters", field, maxRunes)
		return trimmed
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			fields[field] = field + " must not contain control characters"
			break
		}
	}
	return trimmed
}

// adminOptionalText normalizes one optional string field. An absent or null key
// and an empty value all become nil, matching the NULL column semantics.
func adminOptionalText(field string, value domain.OptionalString, maxRunes int, fields map[string]string) domain.OptionalString {
	if !value.Set || value.Value == nil {
		return domain.OptionalString{Set: value.Set}
	}
	trimmed := adminText(field, *value.Value, maxRunes, false, fields)
	if trimmed == "" {
		return domain.OptionalString{Set: true}
	}
	return domain.OptionalString{Value: &trimmed, Set: true}
}

// adminDateInRange reports whether a calendar date fits MariaDB's DATE range.
func adminDateInRange(value time.Time) bool {
	year := value.UTC().Year()
	return year >= 1000 && year <= 9999
}

// validateAdminDate records a field error for a date outside the allowed range.
func validateAdminDate(field string, value domain.OptionalDate, fields map[string]string) {
	if value.Set && value.Value != nil && !adminDateInRange(*value.Value) {
		fields[field] = field + " must be between 1000-01-01 and 9999-12-31"
	}
}

// Create adds one EQUID and quantity. Item metadata, lifecycle dates and the
// normalized location are all derived server-side; warnings are non-fatal.
func (s *AdminInventoryService) Create(ctx context.Context, in domain.CreateItemInput) (AdminWriteResult, error) {
	if err := s.requireReady(); err != nil {
		return AdminWriteResult{}, err
	}
	if err := validateActor(in.Actor); err != nil {
		return AdminWriteResult{}, err
	}
	prepared, row, warnings, err := s.prepareCreate(ctx, in)
	if err != nil {
		return AdminWriteResult{}, err
	}
	return s.withDeadlockRetry("create", func() (AdminWriteResult, error) {
		return s.createAttempt(ctx, prepared, row, warnings)
	})
}

// dateOffsets reads both lifecycle offsets once from Settings.
func (s *AdminInventoryService) dateOffsets(ctx context.Context) (int, int, error) {
	if s.settings == nil {
		return 0, 0, fmt.Errorf("%w: settings are unavailable", domain.ErrUnavailable)
	}
	values, err := s.settings.Values(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: settings are unavailable", domain.ErrUnavailable)
	}
	openDays, err := importDateSetting(values, "GuildOpenDays")
	if err != nil {
		return 0, 0, err
	}
	bazaarDays, err := importDateSetting(values, "BazaarDays")
	if err != nil {
		return 0, 0, err
	}
	return openDays, bazaarDays, nil
}

// withDeadlockRetry retries one deadlocked write once; the attempt closure
// captures the timestamp, so the retry uses the same value.
func (s *AdminInventoryService) withDeadlockRetry(operation string, attempt func() (AdminWriteResult, error)) (AdminWriteResult, error) {
	result, err := attempt()
	var retry *domain.RetryableError
	if err != nil && errors.As(err, &retry) {
		s.logger.Warn("admin write deadlock; retrying once", "operation", operation)
		result, err = attempt()
	}
	return result, err
}

// withIdentityUnresolvedWarning replaces the generic missing-metadata warning
// with the placeholder-identity advisory. The placeholder is not "an EQUID
// absent from Items": the row has no resolved identity yet, and the stored name
// is what identifies it until a formal repair workflow exists.
func withIdentityUnresolvedWarning(warnings []ItemWarning, name string) []ItemWarning {
	kept := make([]ItemWarning, 0, len(warnings)+1)
	for _, warning := range warnings {
		if warning.Code == ItemWarningMetadataMissing {
			continue
		}
		kept = append(kept, warning)
	}
	return append(kept, ItemWarning{
		Code: ItemWarningIdentityUnresolved, Field: "equid",
		Detail: fmt.Sprintf("EQUID %d is the unresolved-identity placeholder; the entered name %q is authoritative",
			domain.UnresolvedEQUID, name),
	})
}

// prepareCreate validates the request, resolves metadata, derives the dates and
// builds the row template shared by every created row.
func (s *AdminInventoryService) prepareCreate(ctx context.Context, in domain.CreateItemInput) (domain.CreateItemInput, domain.GuildBankItem, []ItemWarning, error) {
	fields := make(map[string]string)
	switch in.ItemType {
	case domain.ItemTypeItem, domain.ItemTypeSpell, domain.ItemTypeTradeskill:
		if in.Quantity < 1 {
			fields["quantity"] = "quantity must be at least 1"
		}
	default:
		fields["itemType"] = "itemType must be Item, Spell or Tradeskill"
	}
	in.Name = adminText("name", in.Name, AdminMaxNameRunes, false, fields)
	// Name-first identity (owner decision 2026-11-26): an omitted EQUID is
	// resolved from an exact item name. A unique match supplies the identity, an
	// ambiguous name returns the candidate list instead of guessing, and an
	// unknown name stores the documented unresolved placeholder with the entered
	// name authoritative.
	unresolvedIdentity := false
	switch {
	case in.EQUID == 0:
		switch {
		case strings.TrimSpace(in.Name) == "":
			fields["name"] = "enter an item name or supply an EQUID"
			fields["equid"] = "supply an EQUID or enter an item name"
		case s.itemNames == nil:
			fields["equid"] = "item name lookup is unavailable; supply an EQUID"
		default:
			resolution, err := s.itemNames.Resolve(ctx, in.Name)
			if err != nil {
				return in, domain.GuildBankItem{}, nil, err
			}
			switch resolution.Status {
			case ItemNameStatusUnique:
				in.EQUID = resolution.Match.EQUID
				in.Name = resolution.Match.Name
			case ItemNameStatusAmbiguous:
				return in, domain.GuildBankItem{}, nil, &domain.ItemNameAmbiguousError{
					Name: resolution.Name, Candidates: resolution.Candidates,
				}
			default:
				in.EQUID = domain.UnresolvedEQUID
				in.Name = resolution.Name
				unresolvedIdentity = true
			}
		}
	case domain.IsUnresolvedEQUID(in.EQUID):
		fields["equid"] = fmt.Sprintf("%d is reserved for unresolved identities and cannot be supplied", domain.UnresolvedEQUID)
	case in.EQUID > math.MaxUint32:
		fields["equid"] = "equid must be between 1 and 4294967295"
	}
	in.SourceLocation = adminOptionalText("sourceLocation", in.SourceLocation, AdminMaxLocationRunes, fields)
	in.GivenTo = adminOptionalText("givenTo", in.GivenTo, AdminMaxGivenToRunes, fields)
	// Active rows must not carry a recipient. A whole-record disposition is
	// completed through the issue or save-and-remove paths, not a plain create.
	if in.GivenTo.String() != "" {
		fields["givenTo"] = "givenTo cannot be set on an active row; use an issue operation to complete a whole-record disposition"
	}
	validateAdminDate("dateOpen", in.DateOpen, fields)
	validateAdminDate("dateBazaar", in.DateBazaar, fields)
	if len(fields) > 0 {
		return in, domain.GuildBankItem{}, nil, &domain.ValidationError{Fields: fields}
	}
	if s.metadata == nil {
		return in, domain.GuildBankItem{}, nil, domain.ErrUnavailable
	}
	meta, err := s.metadata.Resolve(ctx, domain.ItemReference{EQUID: in.EQUID, Name: in.Name})
	if err != nil {
		return in, domain.GuildBankItem{}, nil, err
	}
	// The source is authoritative when it is present. A source-flagged
	// tradeskill overrides a submitted Item or Spell; a submitted Tradeskill
	// against a resolved non-tradeskill row is a field error. Missing metadata
	// keeps the submitted category because there is no source fact to compare.
	if !meta.MetadataMissing {
		if meta.Tradeskill {
			in.ItemType = domain.ItemTypeTradeskill
		} else if in.ItemType == domain.ItemTypeTradeskill {
			return in, domain.GuildBankItem{}, nil,
				domain.NewValidationError("itemType", "the resolved item is not a tradeskill")
		}
	}
	// The quantity cap is applied after the authoritative type is known, so a
	// legitimate tradeskill quantity is not rejected because the caller first
	// selected Item.
	if in.ItemType == domain.ItemTypeItem && uint64(in.Quantity) > uint64(AdminMaxItemQuantity) {
		return in, domain.GuildBankItem{}, nil, domain.NewValidationError("quantity",
			fmt.Sprintf("quantity must be between 1 and %d for an item", AdminMaxItemQuantity))
	}
	name := meta.Name
	classString, raceString := meta.ClassString, meta.RaceString
	missing := meta.MetadataMissing
	if missing {
		if in.Name == "" {
			return in, domain.GuildBankItem{}, nil,
				domain.NewValidationError("name", "name is required when item metadata is missing")
		}
		name, classString, raceString = in.Name, "", ""
	}
	warnings := make([]ItemWarning, 0, len(meta.Warnings)+1)
	warnings = append(warnings, meta.Warnings...)
	// A name that differs from the resolved metadata name is advisory only:
	// metadata still wins and the stored row is unchanged. The warning lets the
	// officer see that the metadata name, not the typed name, is what is stored.
	if !missing {
		if entered := strings.TrimSpace(in.Name); entered != "" &&
			!strings.EqualFold(entered, strings.TrimSpace(meta.Name)) {
			warnings = append(warnings, ItemWarning{
				Code: ItemWarningNameMismatch, Field: "name",
				Detail: fmt.Sprintf("the entered name %q differs from the metadata name %q, which is stored",
					entered, meta.Name),
			})
		}
	}
	if unresolvedIdentity {
		warnings = withIdentityUnresolvedWarning(warnings, in.Name)
	}

	now := s.now().UTC()
	added := utcDate(now)
	open, bazaar := added, added
	bothDefault := !in.DateOpen.Set && !in.DateBazaar.Set
	openDays, bazaarDays := 0, 0
	if !in.DateOpen.Set || !in.DateBazaar.Set {
		openDays, bazaarDays, err = s.dateOffsets(ctx)
		if err != nil {
			return in, domain.GuildBankItem{}, nil, err
		}
	}
	if in.DateOpen.Set && in.DateOpen.Value != nil {
		open = utcDate(*in.DateOpen.Value)
	} else {
		open = added.AddDate(0, 0, openDays)
	}
	if in.DateBazaar.Set && in.DateBazaar.Value != nil {
		bazaar = utcDate(*in.DateBazaar.Value)
	} else {
		bazaar = added.AddDate(0, 0, bazaarDays)
	}
	switch {
	case !open.Before(added) && !bazaar.Before(added) && !open.After(bazaar):
		// window is valid
	case bothDefault && open.After(bazaar):
		return in, domain.GuildBankItem{}, nil,
			fmt.Errorf("%w: GuildOpenDays is greater than BazaarDays", ErrSettingsInvalid)
	case open.Before(added):
		field := "dateOpen"
		if !in.DateOpen.Set {
			field = "dateBazaar"
		}
		return in, domain.GuildBankItem{}, nil,
			domain.NewValidationError(field, field+" cannot be before the date added")
	case bazaar.Before(added):
		return in, domain.GuildBankItem{}, nil,
			domain.NewValidationError("dateBazaar", "dateBazaar cannot be before the date added")
	default:
		field := "dateOpen"
		if in.DateBazaar.Set && !in.DateOpen.Set {
			field = "dateBazaar"
		}
		return in, domain.GuildBankItem{}, nil,
			domain.NewValidationError(field, field+" cannot be after the other lifecycle date")
	}

	location := NormalizeAdminLocation(in.SourceLocation.String())
	for _, warning := range location.Warnings {
		warnings = append(warnings, ItemWarning{Code: warning.Code, Field: warning.Field, Detail: warning.Detail})
	}
	row := domain.GuildBankItem{
		ItemType: in.ItemType, EQUID: in.EQUID, MetadataMissingFg: missing,
		Name: name, ClassString: classString, RaceString: raceString,
		SlotsMask: meta.SlotsMask, SlotsKnown: meta.SlotsKnown,
		DateAdded: added, DateOpen: open, DateBazaar: bazaar, Quantity: in.Quantity,
		SourceLocation: in.SourceLocation.String(), LocationGroup: location.Group,
		LocationSort: TruncateRunes(location.Sort, 80),
		GivenTo:      in.GivenTo.String(), DeletedFg: false,
		ModAt: now, ModBy: in.Actor.UserName, ModByUserID: &in.Actor.UserID,
		NameSort: TruncateRunes(NaturalSortKey(name), 160),
	}
	return in, row, warnings, nil
}

// createAttempt performs one locked create transaction and its audit row.
func (s *AdminInventoryService) createAttempt(ctx context.Context, in domain.CreateItemInput,
	row domain.GuildBankItem, warnings []ItemWarning) (AdminWriteResult, error) {
	tx, err := s.store.BeginAdminWrite(ctx)
	if err != nil {
		return AdminWriteResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if IsMergeableItemType(row.ItemType) && !domain.IsUnresolvedEQUID(row.EQUID) {
		targets, err := tx.FindActiveMergeTargets(ctx, row.ItemType, row.EQUID)
		if err != nil {
			return AdminWriteResult{}, err
		}
		if len(targets) > 0 {
			if in.DateOpen.Set {
				return AdminWriteResult{}, domain.NewValidationError("dateOpen",
					fmt.Sprintf("a %s that merges into an existing row cannot set dateOpen",
						strings.ToLower(string(row.ItemType))))
			}
			if in.DateBazaar.Set {
				return AdminWriteResult{}, domain.NewValidationError("dateBazaar",
					fmt.Sprintf("a %s that merges into an existing row cannot set dateBazaar",
						strings.ToLower(string(row.ItemType))))
			}
			target := targets[0]
			if len(targets) > 1 {
				warningCode := ItemWarningDuplicateSpellTarget
				noun := "spell"
				if row.ItemType == domain.ItemTypeTradeskill {
					warningCode = ItemWarningDuplicateTradeskillTarget
					noun = "tradeskill"
				}
				warnings = append(warnings, ItemWarning{
					Code: warningCode, Field: "equid",
					Detail: fmt.Sprintf("%d active %s rows matched; quantity added to the lowest ID %d",
						len(targets), noun, target.ID),
				})
			}
			sum := uint64(target.Quantity) + uint64(in.Quantity)
			if sum > math.MaxUint32 {
				return AdminWriteResult{}, domain.NewValidationError("quantity",
					fmt.Sprintf("the merged %s quantity exceeds the storage range",
						strings.ToLower(string(row.ItemType))))
			}
			if err := tx.AddMergeQuantity(ctx, target.ID, row.ItemType, in.Quantity, row.ModAt, in.Actor); err != nil {
				return AdminWriteResult{}, err
			}
			movement := newMovement(target, domain.MovementReceive, in.Quantity, uint32(sum),
				"", "", target.SourceLocation, "", in.Actor, row.ModAt, in.CorrelationID, "")
			movementID, err := tx.InsertMovement(ctx, movement)
			if err != nil {
				return AdminWriteResult{}, err
			}
			movement.MovementID = movementID
			entry, err := mergeQuantityAudit(target, uint32(sum), in, movement, row.ItemType, row.ModAt)
			if err != nil {
				return AdminWriteResult{}, err
			}
			if err := tx.InsertAudit(ctx, entry); err != nil {
				return AdminWriteResult{}, err
			}
			if err := tx.Commit(); err != nil {
				return AdminWriteResult{}, err
			}
			committed = true
			target.Quantity = uint32(sum)
			target.ModAt = row.ModAt
			target.ModBy = in.Actor.UserName
			actorID := in.Actor.UserID
			target.ModByUserID = &actorID
			return AdminWriteResult{
				Item: target, CreatedIDs: []int64{}, CreatedCount: 0,
				Warnings: warnings, Changed: true, Movement: &movement,
			}, nil
		}
	}

	// QTY-07: manual create follows the import model. One row stores the
	// entered quantity; an ordinary item is no longer expanded per unit.
	rows := []domain.GuildBankItem{row}
	ids, err := tx.InsertInventory(ctx, rows)
	if err != nil {
		return AdminWriteResult{}, err
	}
	if len(ids) != len(rows) {
		return AdminWriteResult{}, fmt.Errorf("%w: inserted inventory id count mismatch", domain.ErrConflict)
	}
	item := adminItemFromRow(rows[0], ids[0])
	movement := newMovement(item, domain.MovementReceive, row.Quantity, row.Quantity,
		"", "", row.SourceLocation, "", in.Actor, row.ModAt, in.CorrelationID, "")
	movementID, err := tx.InsertMovement(ctx, movement)
	if err != nil {
		return AdminWriteResult{}, err
	}
	movement.MovementID = movementID
	entry, err := createAudit(rows[0], in, ids, &movement)
	if err != nil {
		return AdminWriteResult{}, err
	}
	if err := tx.InsertAudit(ctx, entry); err != nil {
		return AdminWriteResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return AdminWriteResult{}, err
	}
	committed = true

	created := ids
	if len(created) > 10000 {
		created = created[:10000]
	}
	return AdminWriteResult{
		Item: item, CreatedIDs: created, CreatedCount: len(ids),
		Warnings: warnings, Changed: true, Movement: &movement,
	}, nil
}

// adminItemFromRow maps a prepared insert row plus its generated ID.
func adminItemFromRow(row domain.GuildBankItem, id int64) domain.AdminInventoryItem {
	return domain.AdminInventoryItem{
		ID: id, EQUID: row.EQUID, Name: row.Name, ItemType: row.ItemType,
		Quantity: row.Quantity, ClassString: row.ClassString, RaceString: row.RaceString,
		MetadataMissingFg: row.MetadataMissingFg,
		SlotsMask:         row.SlotsMask, SlotsKnown: row.SlotsKnown,
		SourceLocation: row.SourceLocation,
		LocationGroup:  row.LocationGroup, LocationSort: row.LocationSort,
		GivenTo: row.GivenTo, DeletedFg: row.DeletedFg, NameSort: row.NameSort,
		DateAdded: row.DateAdded, DateOpen: row.DateOpen, DateBazaar: row.DateBazaar,
		ModAt: row.ModAt, ModBy: row.ModBy, ModByUserID: row.ModByUserID,
	}
}

func adminDateText(value time.Time) string { return value.UTC().Format("2006-01-02") }

// createAudit builds the redacted ITEM_CREATED payload. createdIds is bounded
// to the first 100 IDs; createdIdCount carries the total when larger.
func createAudit(row domain.GuildBankItem, in domain.CreateItemInput, ids []int64,
	movement *domain.InventoryMovement) (domain.AuditEntry, error) {
	createdIDs := ids
	if len(createdIDs) > 100 {
		createdIDs = createdIDs[:100]
	}
	payload := map[string]any{
		"equid": row.EQUID, "itemType": string(row.ItemType), "name": row.Name,
		"quantity": in.Quantity, "sourceLocation": row.SourceLocation,
		"givenTo": row.GivenTo, "metadataMissing": row.MetadataMissingFg,
		"dateOpen": adminDateText(row.DateOpen), "dateBazaar": adminDateText(row.DateBazaar),
		"createdIds": createdIDs,
	}
	for key, value := range movementFields(movement) {
		payload[key] = value
	}
	if len(ids) > len(createdIDs) {
		payload["createdIdCount"] = len(ids)
	}
	newValues, err := json.Marshal(payload)
	if err != nil {
		return domain.AuditEntry{}, err
	}
	return domain.AuditEntry{
		EventDate: row.ModAt, UserID: in.Actor.UserID, UserName: in.Actor.UserName,
		EventType: "ITEM_CREATED", TableName: "GuildBankItems",
		RecordID: fmt.Sprintf("%d", ids[0]), OldValues: json.RawMessage("{}"),
		NewValues: newValues, CorrelationID: in.CorrelationID, SourceIP: in.SourceIP,
	}, nil
}

// mergeQuantityAudit builds the ITEM_UPDATED payload for a spell or tradeskill
// quantity merge. The event vocabulary stays unchanged.
func mergeQuantityAudit(target domain.AdminInventoryItem, sum uint32, in domain.CreateItemInput,
	movement domain.InventoryMovement, itemType domain.ItemType, at time.Time) (domain.AuditEntry, error) {
	oldValues, err := json.Marshal(map[string]any{"quantity": target.Quantity})
	if err != nil {
		return domain.AuditEntry{}, err
	}
	payload := map[string]any{"quantity": sum, "added": in.Quantity, "itemType": string(itemType)}
	for key, value := range movementFields(&movement) {
		payload[key] = value
	}
	newValues, err := json.Marshal(payload)
	if err != nil {
		return domain.AuditEntry{}, err
	}
	notes := "spell quantity merged"
	if itemType == domain.ItemTypeTradeskill {
		notes = "tradeskill quantity merged"
	}
	return domain.AuditEntry{
		EventDate: at, UserID: in.Actor.UserID, UserName: in.Actor.UserName,
		EventType: "ITEM_UPDATED", TableName: "GuildBankItems",
		RecordID: fmt.Sprintf("%d", target.ID), OldValues: oldValues,
		NewValues: newValues, Notes: notes,
		CorrelationID: in.CorrelationID, SourceIP: in.SourceIP,
	}, nil
}

// Update applies the editable fields of one row. SourceLocation and the lifecycle
// dates are required; quantity and givenTo are optional. A zero quantity leaves
// the stored quantity untouched, and an omitted givenTo preserves the stored
// recipient. DateAdded, identity and the name sort never change.
func (s *AdminInventoryService) Update(ctx context.Context, in domain.UpdateItemInput) (AdminWriteResult, error) {
	if err := s.requireReady(); err != nil {
		return AdminWriteResult{}, err
	}
	if err := validateActor(in.Actor); err != nil {
		return AdminWriteResult{}, err
	}
	if in.ID <= 0 {
		return AdminWriteResult{}, domain.ErrNotFound
	}
	fields := make(map[string]string)
	// A zero quantity means "leave the stored quantity unchanged". The generic
	// update contract does not change stock levels; movement operations do.
	if in.ExpectedModAt.IsZero() {
		fields["expectedModAt"] = "expectedModAt is required"
	}
	if !in.SourceLocation.Set {
		fields["sourceLocation"] = "sourceLocation is required (use null to clear)"
	} else {
		in.SourceLocation = adminOptionalText("sourceLocation", in.SourceLocation, AdminMaxLocationRunes, fields)
	}
	// GivenTo is optional on an ordinary edit: omitting it preserves the stored
	// value. When supplied it is still bounded and must satisfy the active-row
	// invariant below.
	if in.GivenTo.Set {
		in.GivenTo = adminOptionalText("givenTo", in.GivenTo, AdminMaxGivenToRunes, fields)
	}
	// A plain edit may not leave a recipient on an active row. Save-and-remove
	// is the approved whole-record disposition and is exempt.
	if !in.Remove && in.GivenTo.String() != "" {
		fields["givenTo"] = "givenTo cannot be set on an active row; save and remove to complete a whole-record disposition"
	}
	if !in.DateOpen.Set {
		fields["dateOpen"] = "dateOpen is required (use null to reset)"
	} else {
		validateAdminDate("dateOpen", in.DateOpen, fields)
	}
	if !in.DateBazaar.Set {
		fields["dateBazaar"] = "dateBazaar is required (use null to reset)"
	} else {
		validateAdminDate("dateBazaar", in.DateBazaar, fields)
	}
	if len(fields) > 0 {
		return AdminWriteResult{}, &domain.ValidationError{Fields: fields}
	}
	return s.withDeadlockRetry("update", func() (AdminWriteResult, error) {
		return s.updateAttempt(ctx, in)
	})
}

func (s *AdminInventoryService) updateAttempt(ctx context.Context, in domain.UpdateItemInput) (AdminWriteResult, error) {
	tx, err := s.store.BeginAdminWrite(ctx)
	if err != nil {
		return AdminWriteResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	current, err := tx.LockInventory(ctx, in.ID)
	if err != nil {
		return AdminWriteResult{}, err
	}
	if current.DeletedFg {
		return AdminWriteResult{}, fmt.Errorf("%w: inventory row is removed", domain.ErrConflict)
	}
	if !sameModAt(current.ModAt, in.ExpectedModAt) {
		return AdminWriteResult{}, fmt.Errorf("%w: the record changed since it was loaded", domain.ErrConflict)
	}
	if in.Quantity != 0 && current.ItemType == domain.ItemTypeItem && uint64(in.Quantity) > uint64(AdminMaxItemQuantity) {
		return AdminWriteResult{}, domain.NewValidationError("quantity",
			fmt.Sprintf("quantity must be between 1 and %d for an item", AdminMaxItemQuantity))
	}
	// A zero quantity leaves the stored quantity unchanged. GivenTo is likewise
	// optional: an omitted value preserves the stored recipient.
	quantity := current.Quantity
	if in.Quantity != 0 {
		quantity = in.Quantity
	}
	givenTo := current.GivenTo
	if in.GivenTo.Set {
		givenTo = in.GivenTo.String()
	}

	open, bazaar := current.DateOpen, current.DateBazaar
	openDays, bazaarDays := 0, 0
	needSettings := in.DateOpen.Reset() || in.DateBazaar.Reset()
	if needSettings {
		openDays, bazaarDays, err = s.dateOffsets(ctx)
		if err != nil {
			return AdminWriteResult{}, err
		}
	}
	resetFromSettings := false
	if in.DateOpen.Value != nil {
		open = utcDate(*in.DateOpen.Value)
	} else if needSettings {
		open = current.DateAdded.AddDate(0, 0, openDays)
		resetFromSettings = true
	}
	if in.DateBazaar.Value != nil {
		bazaar = utcDate(*in.DateBazaar.Value)
	} else if needSettings {
		bazaar = current.DateAdded.AddDate(0, 0, bazaarDays)
		resetFromSettings = true
	}
	switch {
	case open.Before(current.DateAdded):
		return AdminWriteResult{}, domain.NewValidationError("dateOpen", "dateOpen cannot be before the date added")
	case bazaar.Before(current.DateAdded):
		return AdminWriteResult{}, domain.NewValidationError("dateBazaar", "dateBazaar cannot be before the date added")
	case open.After(bazaar):
		if resetFromSettings {
			return AdminWriteResult{}, fmt.Errorf("%w: GuildOpenDays is greater than BazaarDays", ErrSettingsInvalid)
		}
		field := "dateOpen"
		if in.DateOpen.Value != nil && in.DateBazaar.Value == nil {
			field = "dateBazaar"
		}
		return AdminWriteResult{}, domain.NewValidationError(field, field+" cannot be after the other lifecycle date")
	}

	location := NormalizeAdminLocation(in.SourceLocation.String())
	warnings := make([]ItemWarning, 0, 1)
	for _, warning := range location.Warnings {
		warnings = append(warnings, ItemWarning{Code: warning.Code, Field: warning.Field, Detail: warning.Detail})
	}

	changed := make(map[string]bool, 5)
	if in.Quantity != 0 && in.Quantity != current.Quantity {
		changed["quantity"] = true
	}
	if in.SourceLocation.String() != current.SourceLocation {
		changed["sourceLocation"] = true
	}
	if in.GivenTo.Set && in.GivenTo.String() != current.GivenTo {
		changed["givenTo"] = true
	}
	if !sameDay(open, current.DateOpen) {
		changed["dateOpen"] = true
	}
	if !sameDay(bazaar, current.DateBazaar) {
		changed["dateBazaar"] = true
	}
	if len(changed) == 0 && !in.Remove {
		if err := tx.Commit(); err != nil {
			return AdminWriteResult{}, err
		}
		committed = true
		return AdminWriteResult{Item: current, Warnings: warnings, Changed: false}, nil
	}

	modAt := s.now().UTC()
	row := domain.AdminUpdateRow{
		ID: current.ID, SourceLocation: in.SourceLocation.String(),
		LocationGroup: location.Group, LocationSort: TruncateRunes(location.Sort, 80),
		GivenTo: givenTo, ModAt: modAt, Actor: in.Actor,
	}
	if changed["quantity"] {
		value := quantity
		row.Quantity = &value
	}
	if changed["dateOpen"] {
		value := open
		row.DateOpen = &value
	}
	if changed["dateBazaar"] {
		value := bazaar
		row.DateBazaar = &value
	}
	// AI-02: when the administrator asks to save and remove, the field update
	// and the soft delete happen in this one transaction. The ITEM_UPDATED row
	// is written only when editable fields actually changed; ITEM_REMOVED is
	// always written. Both share the request's correlation ID.
	if len(changed) > 0 {
		if err := tx.UpdateInventory(ctx, row); err != nil {
			return AdminWriteResult{}, err
		}
	}
	var movement *domain.InventoryMovement
	if in.Remove {
		if err := tx.SetDeleted(ctx, current.ID, true, modAt, in.Actor); err != nil {
			return AdminWriteResult{}, err
		}
		writtenOff := newMovement(current, domain.MovementWriteOff, quantity, 0,
			givenTo, current.SourceLocation, "", "", in.Actor, modAt,
			in.CorrelationID, "")
		movementID, err := tx.InsertMovement(ctx, writtenOff)
		if err != nil {
			return AdminWriteResult{}, err
		}
		writtenOff.MovementID = movementID
		movement = &writtenOff
	}
	if len(changed) > 0 {
		entry, err := updateAudit(current, changed, in, open, bazaar, modAt)
		if err != nil {
			return AdminWriteResult{}, err
		}
		if err := tx.InsertAudit(ctx, entry); err != nil {
			return AdminWriteResult{}, err
		}
	}
	if in.Remove {
		entry, err := stateAudit(current, true, movement, in.Actor, modAt, in.CorrelationID, in.SourceIP)
		if err != nil {
			return AdminWriteResult{}, err
		}
		if err := tx.InsertAudit(ctx, entry); err != nil {
			return AdminWriteResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AdminWriteResult{}, err
	}
	committed = true

	updated := current
	updated.Quantity = quantity
	updated.SourceLocation = in.SourceLocation.String()
	updated.LocationGroup = location.Group
	updated.LocationSort = TruncateRunes(location.Sort, 80)
	updated.GivenTo = givenTo
	updated.DateOpen = open
	updated.DateBazaar = bazaar
	updated.DeletedFg = in.Remove
	updated.ModAt = modAt
	updated.ModBy = in.Actor.UserName
	actorID := in.Actor.UserID
	updated.ModByUserID = &actorID
	return AdminWriteResult{
		Item: updated, Warnings: warnings, Changed: true,
		FieldsChanged: len(changed) > 0, Movement: movement,
	}, nil
}

func sameModAt(stored, expected time.Time) bool {
	return stored.UTC().Truncate(time.Microsecond).Equal(expected.UTC().Truncate(time.Microsecond))
}

func sameDay(a, b time.Time) bool {
	return utcDate(a).Equal(utcDate(b))
}

// updateAudit writes only the editable fields that actually changed.
func updateAudit(current domain.AdminInventoryItem, changed map[string]bool,
	in domain.UpdateItemInput, open, bazaar, at time.Time) (domain.AuditEntry, error) {
	oldValues := make(map[string]any, len(changed))
	newValues := make(map[string]any, len(changed))
	if changed["quantity"] {
		oldValues["quantity"] = current.Quantity
		newValues["quantity"] = in.Quantity
	}
	if changed["sourceLocation"] {
		oldValues["sourceLocation"] = current.SourceLocation
		newValues["sourceLocation"] = in.SourceLocation.String()
	}
	if changed["givenTo"] {
		oldValues["givenTo"] = current.GivenTo
		newValues["givenTo"] = in.GivenTo.String()
	}
	if changed["dateOpen"] {
		oldValues["dateOpen"] = adminDateText(current.DateOpen)
		newValues["dateOpen"] = adminDateText(open)
	}
	if changed["dateBazaar"] {
		oldValues["dateBazaar"] = adminDateText(current.DateBazaar)
		newValues["dateBazaar"] = adminDateText(bazaar)
	}
	oldJSON, err := json.Marshal(oldValues)
	if err != nil {
		return domain.AuditEntry{}, err
	}
	newJSON, err := json.Marshal(newValues)
	if err != nil {
		return domain.AuditEntry{}, err
	}
	return domain.AuditEntry{
		EventDate: at, UserID: in.Actor.UserID, UserName: in.Actor.UserName,
		EventType: "ITEM_UPDATED", TableName: "GuildBankItems",
		RecordID: fmt.Sprintf("%d", current.ID), OldValues: oldJSON,
		NewValues: newJSON, CorrelationID: in.CorrelationID, SourceIP: in.SourceIP,
	}, nil
}

// Remove soft-deletes one active row and writes ITEM_REMOVED.
func (s *AdminInventoryService) Remove(ctx context.Context, id int64, expected time.Time,
	actor domain.Actor, correlationID, sourceIP string) (AdminWriteResult, error) {
	return s.setDeleted(ctx, id, expected, true, actor, correlationID, sourceIP)
}

// Restore clears the soft delete of one removed row and writes ITEM_UPDATED
// with the fixed note "restored".
func (s *AdminInventoryService) Restore(ctx context.Context, id int64, expected time.Time,
	actor domain.Actor, correlationID, sourceIP string) (AdminWriteResult, error) {
	return s.setDeleted(ctx, id, expected, false, actor, correlationID, sourceIP)
}

func (s *AdminInventoryService) setDeleted(ctx context.Context, id int64, expected time.Time,
	deleted bool, actor domain.Actor, correlationID, sourceIP string) (AdminWriteResult, error) {
	if err := s.requireReady(); err != nil {
		return AdminWriteResult{}, err
	}
	if err := validateActor(actor); err != nil {
		return AdminWriteResult{}, err
	}
	if id <= 0 {
		return AdminWriteResult{}, domain.ErrNotFound
	}
	fields := make(map[string]string)
	if expected.IsZero() {
		fields["expectedModAt"] = "expectedModAt is required"
	}
	if len(fields) > 0 {
		return AdminWriteResult{}, &domain.ValidationError{Fields: fields}
	}
	return s.withDeadlockRetry("state", func() (AdminWriteResult, error) {
		return s.setDeletedAttempt(ctx, id, expected, deleted, actor, correlationID, sourceIP)
	})
}

func (s *AdminInventoryService) setDeletedAttempt(ctx context.Context, id int64, expected time.Time,
	deleted bool, actor domain.Actor, correlationID, sourceIP string) (AdminWriteResult, error) {
	tx, err := s.store.BeginAdminWrite(ctx)
	if err != nil {
		return AdminWriteResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	current, err := tx.LockInventory(ctx, id)
	if err != nil {
		return AdminWriteResult{}, err
	}
	if !deleted && current.ConsolidatedInto != nil {
		return AdminWriteResult{}, fmt.Errorf("%w: the record was consolidated into row %d and cannot be restored",
			domain.ErrConflict, *current.ConsolidatedInto)
	}
	if current.DeletedFg == deleted {
		if deleted {
			return AdminWriteResult{}, fmt.Errorf("%w: the record is already removed", domain.ErrConflict)
		}
		return AdminWriteResult{}, fmt.Errorf("%w: the record is not removed", domain.ErrConflict)
	}
	if !sameModAt(current.ModAt, expected) {
		return AdminWriteResult{}, fmt.Errorf("%w: the record changed since it was loaded", domain.ErrConflict)
	}
	at := s.now().UTC()
	if err := tx.SetDeleted(ctx, id, deleted, at, actor); err != nil {
		return AdminWriteResult{}, err
	}
	movementType := domain.MovementReceive
	recipient := ""
	if !deleted && current.GivenTo != "" {
		movementType = domain.MovementReturn
		recipient = current.GivenTo
		// A whole-issued row restored to active must clear GivenTo (OD-02).
		clearRow := domain.AdminUpdateRow{
			ID:             current.ID,
			SourceLocation: current.SourceLocation,
			LocationGroup:  current.LocationGroup,
			LocationSort:   current.LocationSort,
			GivenTo:        "",
			ModAt:          at,
			Actor:          actor,
		}
		if err := tx.UpdateInventory(ctx, clearRow); err != nil {
			return AdminWriteResult{}, err
		}
	} else if deleted {
		movementType = domain.MovementWriteOff
	}
	movement := newMovement(current, movementType, current.Quantity, current.Quantity,
		recipient, "", current.SourceLocation, "", actor, at, correlationID, "")
	if movementType == domain.MovementWriteOff {
		movement.RemainingQuantity = 0
		movement.FromLocation = current.SourceLocation
		movement.ToLocation = ""
	}
	movementID, err := tx.InsertMovement(ctx, movement)
	if err != nil {
		return AdminWriteResult{}, err
	}
	movement.MovementID = movementID
	entry, err := stateAudit(current, deleted, &movement, actor, at, correlationID, sourceIP)
	if err != nil {
		return AdminWriteResult{}, err
	}
	if err := tx.InsertAudit(ctx, entry); err != nil {
		return AdminWriteResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return AdminWriteResult{}, err
	}
	committed = true
	current.DeletedFg = deleted
	current.ModAt = at
	current.ModBy = actor.UserName
	actorID := actor.UserID
	current.ModByUserID = &actorID
	if !deleted {
		current.GivenTo = ""
	}
	return AdminWriteResult{Item: current, Changed: true, Movement: &movement}, nil
}

func stateAudit(current domain.AdminInventoryItem, deleted bool,
	movement *domain.InventoryMovement, actor domain.Actor, at time.Time,
	correlationID, sourceIP string) (domain.AuditEntry, error) {
	oldJSON, err := json.Marshal(map[string]any{"deletedFg": current.DeletedFg})
	if err != nil {
		return domain.AuditEntry{}, err
	}
	payload := map[string]any{"deletedFg": deleted}
	for key, value := range movementFields(movement) {
		payload[key] = value
	}
	newJSON, err := json.Marshal(payload)
	if err != nil {
		return domain.AuditEntry{}, err
	}
	entryType := "ITEM_UPDATED"
	notes := "restored"
	if deleted {
		entryType, notes = "ITEM_REMOVED", ""
	}
	if movement != nil {
		switch movement.MovementType {
		case domain.MovementWriteOff:
			entryType, notes = "ITEM_WRITTEN_OFF", ""
		case domain.MovementReturn:
			entryType, notes = "ITEM_RETURNED", "restored"
		case domain.MovementReceive:
			entryType, notes = "ITEM_RECEIVED", "restored"
		}
	}
	return domain.AuditEntry{
		EventDate: at, UserID: actor.UserID, UserName: actor.UserName,
		EventType: entryType, TableName: "GuildBankItems",
		RecordID: fmt.Sprintf("%d", current.ID), OldValues: oldJSON,
		NewValues: newJSON, Notes: notes,
		CorrelationID: correlationID, SourceIP: sourceIP,
	}, nil
}

// PreviewRemoveMany validates one page-local bulk-removal selection and returns
// the records that would be removed. It is a read: RemoveMany re-validates every
// record under lock so a preview cannot become a stale authorization.
func (s *AdminInventoryService) PreviewRemoveMany(ctx context.Context, targets []domain.RemoveItemTarget) ([]domain.AdminInventoryItem, error) {
	if err := s.requireReady(); err != nil {
		return nil, err
	}
	if err := validateRemoveTargets(targets); err != nil {
		return nil, err
	}
	items := make([]domain.AdminInventoryItem, 0, len(targets))
	for _, target := range targets {
		item, err := s.store.GetAdminInventory(ctx, target.ID)
		if err != nil {
			return nil, err
		}
		if item.DeletedFg {
			return nil, fmt.Errorf("%w: a selected record is already removed", domain.ErrConflict)
		}
		if !sameModAt(item.ModAt, target.ExpectedModAt) {
			return nil, fmt.Errorf("%w: a selected record changed since the page was loaded", domain.ErrConflict)
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, nil
}

// RemoveMany soft-deletes every selected record in one transaction, locking the
// rows in ascending primary-key order to keep concurrent writers deadlock-free.
// It is all-or-nothing: one stale token, removed row or missing ID rolls back the
// whole selection. Each record gets its own ITEM_REMOVED audit row; all rows of
// the request share the caller's correlation ID (AI-01).
func (s *AdminInventoryService) RemoveMany(ctx context.Context, targets []domain.RemoveItemTarget,
	actor domain.Actor, correlationID, sourceIP string) (domain.BulkRemoveResult, error) {
	if err := s.requireReady(); err != nil {
		return domain.BulkRemoveResult{}, err
	}
	if err := validateActor(actor); err != nil {
		return domain.BulkRemoveResult{}, err
	}
	if err := validateRemoveTargets(targets); err != nil {
		return domain.BulkRemoveResult{}, err
	}
	ordered := append([]domain.RemoveItemTarget(nil), targets...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	result, err := s.removeManyAttempt(ctx, ordered, actor, correlationID, sourceIP)
	var retry *domain.RetryableError
	if err != nil && errors.As(err, &retry) {
		s.logger.Warn("bulk remove deadlock; retrying once", "count", len(ordered))
		result, err = s.removeManyAttempt(ctx, ordered, actor, correlationID, sourceIP)
	}
	return result, err
}

func validateRemoveTargets(targets []domain.RemoveItemTarget) error {
	fields := make(map[string]string)
	switch {
	case len(targets) == 0:
		fields["remove"] = "select at least one record"
	case len(targets) > AdminMaxBulkRemove:
		fields["remove"] = fmt.Sprintf("at most %d records may be removed at once", AdminMaxBulkRemove)
	}
	seen := make(map[int64]bool, len(targets))
	for _, target := range targets {
		if target.ID <= 0 || target.ExpectedModAt.IsZero() {
			fields["remove"] = "every selected record needs an ID and its version token"
			continue
		}
		if seen[target.ID] {
			fields["remove"] = "a record was selected more than once"
			continue
		}
		seen[target.ID] = true
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

func (s *AdminInventoryService) removeManyAttempt(ctx context.Context, targets []domain.RemoveItemTarget,
	actor domain.Actor, correlationID, sourceIP string) (domain.BulkRemoveResult, error) {
	tx, err := s.store.BeginAdminWrite(ctx)
	if err != nil {
		return domain.BulkRemoveResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	at := s.now().UTC()
	items := make([]domain.AdminInventoryItem, 0, len(targets))
	var units uint64

	for _, target := range targets {
		current, err := tx.LockInventory(ctx, target.ID)
		if err != nil {
			return domain.BulkRemoveResult{}, err
		}
		if current.DeletedFg {
			return domain.BulkRemoveResult{}, fmt.Errorf("%w: a selected record is already removed", domain.ErrConflict)
		}
		if !sameModAt(current.ModAt, target.ExpectedModAt) {
			return domain.BulkRemoveResult{}, fmt.Errorf("%w: a selected record changed since the page was loaded", domain.ErrConflict)
		}
		if err := tx.SetDeleted(ctx, current.ID, true, at, actor); err != nil {
			return domain.BulkRemoveResult{}, err
		}
		movement := newMovement(current, domain.MovementWriteOff, current.Quantity, 0,
			"", current.SourceLocation, "", "", actor, at, correlationID, "")
		movementID, err := tx.InsertMovement(ctx, movement)
		if err != nil {
			return domain.BulkRemoveResult{}, err
		}
		movement.MovementID = movementID
		entry, err := stateAudit(current, true, &movement, actor, at, correlationID, sourceIP)
		if err != nil {
			return domain.BulkRemoveResult{}, err
		}
		if err := tx.InsertAudit(ctx, entry); err != nil {
			return domain.BulkRemoveResult{}, err
		}
		current.DeletedFg = true
		current.ModAt = at
		current.ModBy = actor.UserName
		actorID := actor.UserID
		current.ModByUserID = &actorID
		units += uint64(current.Quantity)
		items = append(items, current)
	}
	if err := tx.Commit(); err != nil {
		return domain.BulkRemoveResult{}, err
	}
	committed = true
	return domain.BulkRemoveResult{Items: items, Removed: len(items), Units: uint32(units)}, nil
}

// ListAudit validates the audit filters and reads one page newest-first.
func (s *AdminInventoryService) ListAudit(ctx context.Context, filter domain.AuditFilter) (domain.AuditPage, error) {
	if err := s.requireReady(); err != nil {
		return domain.AuditPage{}, err
	}
	normalized, err := NormalizeAuditFilter(filter)
	if err != nil {
		return domain.AuditPage{}, err
	}
	return s.store.ListAudit(ctx, normalized)
}

// GetAudit reads one audit entry by ID.
func (s *AdminInventoryService) GetAudit(ctx context.Context, id int64) (domain.AuditEntry, error) {
	return s.GetAuditScoped(ctx, id, nil)
}

// GetAuditScoped reads one audit entry and returns ErrNotFound when its event
// type is outside the caller's scope. A known ID must not be a way around the
// list filter: an Officer fetching a USER_* row sees exactly what a missing row
// looks like.
func (s *AdminInventoryService) GetAuditScoped(ctx context.Context, id int64,
	scope []string) (domain.AuditEntry, error) {
	if err := s.requireReady(); err != nil {
		return domain.AuditEntry{}, err
	}
	if id <= 0 {
		return domain.AuditEntry{}, domain.ErrNotFound
	}
	entry, err := s.store.GetAudit(ctx, id)
	if err != nil {
		return domain.AuditEntry{}, err
	}
	if len(scope) > 0 && !auditEventIn(scope, entry.EventType) {
		return domain.AuditEntry{}, domain.ErrNotFound
	}
	return entry, nil
}

// NormalizeAuditFilter validates exact-value filters and paging bounds. Date
// bounds are inclusive UTC calendar dates; To becomes an exclusive next day in
// the repository.
func NormalizeAuditFilter(filter domain.AuditFilter) (domain.AuditFilter, error) {
	fields := make(map[string]string)
	// The requested event type is validated against the caller's scope, so an
	// Officer asking for a USER_* filter receives a validation error rather than
	// a silently empty page.
	allowed := AdminAuditEventTypes
	if len(filter.EventTypes) > 0 {
		allowed = filter.EventTypes
	}
	filter.EventType = strings.TrimSpace(filter.EventType)
	if filter.EventType != "" && !auditEventIn(allowed, filter.EventType) {
		fields["eventType"] = "eventType must be one of the approved values"
	}
	filter.User = strings.TrimSpace(filter.User)
	if len([]rune(filter.User)) > 64 {
		fields["user"] = "user must be at most 64 characters"
	}
	filter.Table = strings.TrimSpace(filter.Table)
	if len([]rune(filter.Table)) > 64 {
		fields["table"] = "table must be at most 64 characters"
	}
	filter.RecordID = strings.TrimSpace(filter.RecordID)
	if len([]rune(filter.RecordID)) > 64 {
		fields["recordId"] = "recordId must be at most 64 characters"
	}
	filter.CorrelationID = strings.TrimSpace(filter.CorrelationID)
	if len([]rune(filter.CorrelationID)) > 36 {
		fields["correlationId"] = "correlationId must be at most 36 characters"
	}
	if filter.From != nil && filter.To != nil && filter.To.Before(*filter.From) {
		fields["to"] = "to must not be before from"
	}
	if filter.Page < 1 || filter.Page > AdminMaxPage {
		fields["page"] = fmt.Sprintf("page must be between 1 and %d", AdminMaxPage)
	}
	if filter.PageSize < 1 || filter.PageSize > AdminAuditMaxPageSize {
		fields["pageSize"] = fmt.Sprintf("pageSize must be between 1 and %d", AdminAuditMaxPageSize)
	}
	if len(fields) > 0 {
		return domain.AuditFilter{}, &domain.ValidationError{Fields: fields}
	}
	return filter, nil
}

func auditEventIn(allowed []string, eventType string) bool {
	for _, candidate := range allowed {
		if candidate == eventType {
			return true
		}
	}
	return false
}

func auditEventAllowed(eventType string) bool { return auditEventIn(AdminAuditEventTypes, eventType) }
