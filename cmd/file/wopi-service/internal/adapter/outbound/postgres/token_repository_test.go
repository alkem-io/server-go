package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v6"
)

func TestTokenRepository_FindByToken_NotFound(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	repo := NewTokenRepository(mock)

	mock.ExpectQuery("SELECT .+ FROM access_tokens WHERE token").
		WithArgs("missing").
		WillReturnError(pgx.ErrNoRows)

	result, err := repo.FindByToken(context.Background(), "missing")
	if err != nil {
		t.Fatalf("FindByToken error: %v", err)
	}
	if result != nil {
		t.Error("expected nil for not found")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestTokenRepository_DeleteByID(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	repo := NewTokenRepository(mock)
	id := uuid.New()

	mock.ExpectExec("DELETE FROM access_tokens WHERE id").
		WithArgs(pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("DELETE", 1))

	err = repo.DeleteByID(context.Background(), id.String())
	if err != nil {
		t.Fatalf("DeleteByID error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestTokenRepository_DeleteByID_InvalidUUID(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	repo := NewTokenRepository(mock)
	err = repo.DeleteByID(context.Background(), "not-a-uuid")
	if err == nil {
		t.Error("expected error for invalid UUID")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unexpected DB call on invalid UUID: %v", err)
	}
}

func TestTokenRepository_DeleteExpired(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	repo := NewTokenRepository(mock)

	mock.ExpectExec("DELETE FROM access_tokens WHERE expires_at").
		WillReturnResult(pgxmock.NewResult("DELETE", 5))

	count, err := repo.DeleteExpired(context.Background())
	if err != nil {
		t.Fatalf("DeleteExpired error: %v", err)
	}
	if count != 5 {
		t.Errorf("count = %d, want 5", count)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}
