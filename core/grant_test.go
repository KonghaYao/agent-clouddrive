package core

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestGrantAsLifecycleAndAuthorization(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	ownerP, space := owner(t, s, "grant-owner-"+newID())
	readerP := Principal{ID: "grant-reader-" + newID()}
	writerP := Principal{ID: "grant-writer-" + newID()}
	outsider := Principal{ID: "grant-outsider-" + newID()}
	missingSpace := newID()

	grant, err := s.GrantAs(ctx, ownerP, space.ID, readerP.ID, RoleReader)
	if err != nil {
		t.Fatalf("grant reader: %v", err)
	}
	if grant.ActorID != readerP.ID || grant.SpaceID != space.ID || grant.Role != RoleReader || grant.CreatedAt.IsZero() {
		t.Fatalf("unexpected grant: %+v", grant)
	}
	firstCreated := grant.CreatedAt

	grants, err := s.ListGrantsAs(ctx, ownerP, space.ID)
	if err != nil {
		t.Fatalf("list grants: %v", err)
	}
	if len(grants) != 2 {
		t.Fatalf("grants = %+v, want owner and reader", grants)
	}

	// Replacing a role preserves the original created_at and is returned.
	replaced, err := s.GrantAs(ctx, ownerP, space.ID, readerP.ID, RoleWriter)
	if err != nil {
		t.Fatalf("replace grant: %v", err)
	}
	if replaced.Role != RoleWriter || !replaced.CreatedAt.Equal(firstCreated) {
		t.Fatalf("replacement = %+v, want writer with created_at %s", replaced, firstCreated)
	}
	if _, err := s.GrantAs(ctx, ownerP, space.ID, writerP.ID, RoleWriter); err != nil {
		t.Fatalf("grant writer: %v", err)
	}

	// Readers and writers can use the space but cannot manage grants.
	for _, p := range []Principal{readerP, writerP} {
		_, err := s.GrantAs(ctx, p, space.ID, outsider.ID, RoleReader)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("non-owner GrantAs = %v, want forbidden", err)
		}
		err = s.RevokeGrantAs(ctx, p, space.ID, readerP.ID)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("non-owner RevokeGrantAs = %v, want forbidden", err)
		}
		if _, err := s.ListGrantsAs(ctx, p, space.ID); !errors.Is(err, ErrForbidden) {
			t.Fatalf("non-owner ListGrantsAs = %v, want forbidden", err)
		}
	}

	// Outsiders and missing spaces are indistinguishable from not found.
	for _, call := range []func() error{
		func() error {
			_, err := s.GrantAs(ctx, outsider, space.ID, outsider.ID, RoleReader)
			return err
		},
		func() error { return s.RevokeGrantAs(ctx, outsider, space.ID, readerP.ID) },
		func() error { _, err := s.ListGrantsAs(ctx, outsider, space.ID); return err },
		func() error {
			_, err := s.GrantAs(ctx, ownerP, missingSpace, outsider.ID, RoleReader)
			return err
		},
		func() error { return s.RevokeGrantAs(ctx, ownerP, missingSpace, outsider.ID) },
		func() error { _, err := s.ListGrantsAs(ctx, ownerP, missingSpace); return err },
	} {
		if err := call(); !errors.Is(err, ErrNotFound) {
			t.Fatalf("invisible grant operation = %v, want not found", err)
		}
	}

	// Invalid role or target is rejected by the owner.
	if _, err := s.GrantAs(ctx, ownerP, space.ID, outsider.ID, Role("admin")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid role = %v, want invalid_input", err)
	}
	if _, err := s.GrantAs(ctx, ownerP, space.ID, "bad actor", RoleReader); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid actor = %v, want invalid_input", err)
	}

	if err := s.RevokeGrantAs(ctx, ownerP, space.ID, readerP.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	grants, err = s.ListGrantsAs(ctx, ownerP, space.ID)
	if err != nil {
		t.Fatalf("list after revoke: %v", err)
	}
	if len(grants) != 2 {
		t.Fatalf("grants after revoke = %+v, want owner and writer", grants)
	}
	if err := s.RevokeGrantAs(ctx, ownerP, space.ID, writerP.ID); err != nil {
		t.Fatalf("revoke writer: %v", err)
	}
	grants, err = s.ListGrantsAs(ctx, ownerP, space.ID)
	if err != nil {
		t.Fatalf("list after revoking writer: %v", err)
	}
	if len(grants) != 1 || grants[0].ActorID != ownerP.ID || grants[0].Role != RoleOwner {
		t.Fatalf("grants after revoking writer = %+v, want only the owner", grants)
	}
	if err := s.RevokeGrantAs(ctx, ownerP, space.ID, readerP.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke missing grant = %v, want not found", err)
	}
}

func TestGrantAsLastOwnerConflict(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	ownerP, space := owner(t, s, "grant-last-owner-"+newID())

	if _, err := s.GrantAs(ctx, ownerP, space.ID, ownerP.ID, RoleReader); !errors.Is(err, ErrPathConflict) {
		t.Fatalf("demote last owner = %v, want path_conflict", err)
	}
	if err := s.RevokeGrantAs(ctx, ownerP, space.ID, ownerP.ID); !errors.Is(err, ErrPathConflict) {
		t.Fatalf("revoke last owner = %v, want path_conflict", err)
	}

	second := Principal{ID: "grant-second-owner-" + newID()}
	if _, err := s.GrantAs(ctx, ownerP, space.ID, second.ID, RoleOwner); err != nil {
		t.Fatalf("grant second owner: %v", err)
	}
	if _, err := s.GrantAs(ctx, ownerP, space.ID, ownerP.ID, RoleReader); err != nil {
		t.Fatalf("demote with another owner: %v", err)
	}
	if err := s.RevokeGrantAs(ctx, Principal{}, space.ID, second.ID); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("empty principal = %v, want unauthorized", err)
	}
	if err := s.RevokeGrantAs(ctx, second, space.ID, second.ID); !errors.Is(err, ErrPathConflict) {
		t.Fatalf("revoke remaining owner = %v, want path_conflict", err)
	}
}

// TestGrantLastOwnerConcurrent reproduces the two-owner demotion/revocation
// race. Run with -race -count=5; every iteration must leave an owner.
func TestGrantLastOwnerConcurrent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const iterations = 12

	for i := 0; i < iterations; i++ {
		a, space := owner(t, s, "race-a-"+newID())
		b := Principal{ID: "race-b-" + newID()}
		if err := s.GrantRole(ctx, space.ID, b.ID, RoleOwner); err != nil {
			t.Fatalf("grant second owner: %v", err)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			errs[0] = s.GrantRole(ctx, space.ID, b.ID, RoleReader)
		}()
		go func() {
			defer wg.Done()
			<-start
			errs[1] = s.GrantRole(ctx, space.ID, a.ID, RoleReader)
		}()
		close(start)
		wg.Wait()
		for _, err := range errs {
			if err != nil && !errors.Is(err, ErrPathConflict) {
				t.Fatalf("demotion race: %v", err)
			}
		}
		assertOwnerRemains(t, s, space.ID, "demotion")

		a, space = owner(t, s, "race-r-a-"+newID())
		b = Principal{ID: "race-r-b-" + newID()}
		if err := s.GrantRole(ctx, space.ID, b.ID, RoleOwner); err != nil {
			t.Fatalf("grant second owner: %v", err)
		}
		errs = make([]error, 2)
		start = make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			errs[0] = s.RevokeGrant(ctx, space.ID, b.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			errs[1] = s.RevokeGrant(ctx, space.ID, a.ID)
		}()
		close(start)
		wg.Wait()
		for _, err := range errs {
			if err != nil && !errors.Is(err, ErrPathConflict) && !errors.Is(err, ErrNotFound) {
				t.Fatalf("revocation race: %v", err)
			}
		}
		assertOwnerRemains(t, s, space.ID, "revocation")
	}
}

func assertOwnerRemains(t *testing.T, s *Store, spaceID, label string) {
	t.Helper()
	grants, err := s.ListGrants(context.Background(), spaceID)
	if err != nil {
		t.Fatalf("%s: list grants: %v", label, err)
	}
	owners := 0
	for _, g := range grants {
		if g.Role == RoleOwner {
			owners++
		}
	}
	if owners < 1 {
		t.Fatalf("%s: %d owners left: %+v", label, owners, grants)
	}
}
