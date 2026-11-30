package service

import (
	"context"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

func TestCreateForcesSourceTradeskillAndMergesLowestTarget(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	store := newFakeAdmin()
	store.items[12] = domain.AdminInventoryItem{
		ID: 12, EQUID: 700, Name: "Spider Silk", ItemType: domain.ItemTypeTradeskill,
		Quantity: 300, SourceLocation: "Bank 1", LocationGroup: "Bank 1",
		ModAt: now.Add(-time.Hour),
	}
	store.items[40] = domain.AdminInventoryItem{
		ID: 40, EQUID: 700, Name: "Spider Silk", ItemType: domain.ItemTypeTradeskill,
		Quantity: 1, SourceLocation: "Bank 2", LocationGroup: "Bank 2",
		ModAt: now.Add(-time.Hour),
	}
	svc := testAdminService(store, fakeMetadata{
		700: {EQUID: 700, Name: "Spider Silk", SlotsMask: 0, SlotsKnown: true, Tradeskill: true},
	}, now)
	result, err := svc.Create(context.Background(), domain.CreateItemInput{
		ItemType: domain.ItemTypeItem, EQUID: 700, Quantity: 100001,
		Actor: testActor(), CorrelationID: "req",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if result.CreatedCount != 0 || result.Item.ItemType != domain.ItemTypeTradeskill || result.Item.Quantity != 100301 {
		t.Fatalf("result = %+v", result)
	}
	if len(store.movements) != 1 || store.movements[0].MovementType != domain.MovementReceive ||
		store.movements[0].Quantity != 100001 {
		t.Fatalf("movements = %+v", store.movements)
	}
	if len(store.audits) != 1 || store.audits[0].EventType != "ITEM_UPDATED" {
		t.Fatalf("audits = %+v", store.audits)
	}
	if len(result.Warnings) != 1 || result.Warnings[0].Code != ItemWarningDuplicateTradeskillTarget {
		t.Fatalf("warnings = %+v", result.Warnings)
	}
}

func TestCreateRejectsSubmittedTradeskillForResolvedOrdinaryItem(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	svc := testAdminService(newFakeAdmin(), fakeMetadata{
		100: {EQUID: 100, Name: "Sword", SlotsMask: 8192, SlotsKnown: true},
	}, now)
	_, err := svc.Create(context.Background(), domain.CreateItemInput{
		ItemType: domain.ItemTypeTradeskill, EQUID: 100, Quantity: 1, Actor: testActor(),
	})
	validation, ok := err.(*domain.ValidationError)
	if !ok || validation.Fields["itemType"] == "" {
		t.Fatalf("err = %#v, want itemType validation", err)
	}
}

func TestPartialReturnCopiesSlots(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	store := newFakeAdmin()
	store.items[1] = domain.AdminInventoryItem{
		ID: 1, EQUID: 700, Name: "Spider Silk", ItemType: domain.ItemTypeTradeskill,
		Quantity: 5, GivenTo: "Joe", DeletedFg: true, SlotsMask: 18, SlotsKnown: true,
		SourceLocation: "Bank 1", LocationGroup: "Bank 1", NameSort: "spider silk",
		DateAdded: now.AddDate(0, 0, -1), DateOpen: now.AddDate(0, 0, -1), DateBazaar: now.AddDate(0, 0, -1),
		ModAt: now.Add(-time.Hour),
	}
	svc := testAdminService(store, nil, now)
	result, err := svc.Return(context.Background(), domain.ReturnItemInput{
		GuildBankItemID: 1, Quantity: 2, ExpectedModAt: now.Add(-time.Hour),
		Actor: testActor(), CorrelationID: "req",
	})
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	if result.CreatedCount != 1 || !result.Item.SlotsKnown || result.Item.SlotsMask != 18 {
		t.Fatalf("returned item = %+v", result.Item)
	}
}

type noNameReader struct{}

func (noNameReader) FindItemsByName(context.Context, string, int) ([]domain.Item, error) {
	return nil, nil
}

func TestCreateAllowsUnresolvedTradeskillWithoutMerging(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	store := newFakeAdmin()
	svc := testAdminService(store, fakeMetadata{
		4294967295: {EQUID: 4294967295, Name: "Mystery Dust", MetadataMissing: true},
	}, now)
	svc.itemNames = NewItemNameResolver(noNameReader{})
	result, err := svc.Create(context.Background(), domain.CreateItemInput{
		ItemType: domain.ItemTypeTradeskill,
		Quantity: 5, Name: "Mystery Dust", Actor: testActor(),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if result.CreatedCount != 1 || len(store.movements) != 1 || result.Item.ItemType != domain.ItemTypeTradeskill {
		t.Fatalf("result = %+v movements=%+v", result, store.movements)
	}
}
