package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type liveNotesRepo struct {
	*upstreamBillingProbeAccountRepo
	read int
}

func (r *liveNotesRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	result, err := r.upstreamBillingProbeAccountRepo.GetByID(ctx, id)
	r.read++
	if r.read == 1 && err == nil {
		// Settlement and native health events landed after the admin loaded this DTO.
		r.accounts[id].Extra["quota_used"] = 18
		r.accounts[id].Extra["a6_dispatch_health"] = "down"
	}
	return result, err
}

func (r *liveNotesRepo) UpdateNotes(_ context.Context, id int64, notes *string) error {
	r.accounts[id].Notes = notes
	return nil
}

func TestA6NotesPreserveConcurrentQuotaAndHealth(t *testing.T) {
	initial := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
		Extra: map[string]any{"quota_used": 15, "a6_dispatch_health": "up"}}
	repo := &liveNotesRepo{upstreamBillingProbeAccountRepo: &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{7: initial}}}
	svc := &adminServiceImpl{accountRepo: repo}
	note := "  operator notes  "
	row, err := svc.UpdateAccount(context.Background(), 7, &UpdateAccountInput{Notes: &note})
	require.NoError(t, err)
	require.Equal(t, "operator notes", *row.Notes)
	require.Equal(t, 18, row.Extra["quota_used"])
	require.Equal(t, "down", row.Extra["a6_dispatch_health"])
}
