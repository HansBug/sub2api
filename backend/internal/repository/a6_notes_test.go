package repository

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestA6NotesSingleColumnWrite(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		mock.ExpectClose()
		require.NoError(t, db.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	})
	repo := newAccountRepositoryWithSQL(nil, db, nil)
	notes, ok := any(repo).(interface {
		UpdateNotes(context.Context, int64, *string) error
	})
	require.True(t, ok)
	const query = "^UPDATE accounts SET notes = \\$1, updated_at = NOW\\(\\) WHERE id = \\$2 AND deleted_at IS NULL$"
	note := "a human note"
	mock.ExpectExec(query).WithArgs(note, int64(7)).WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, notes.UpdateNotes(context.Background(), 7, &note))
	mock.ExpectExec(query).WithArgs(nil, int64(8)).WillReturnResult(sqlmock.NewResult(0, 0))
	require.ErrorIs(t, notes.UpdateNotes(context.Background(), 8, nil), service.ErrAccountNotFound)
}
