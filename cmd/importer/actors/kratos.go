package actors

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type kratosImport struct {
	pgx.Tx
	orphans []uuid.UUID
}

// Match against the users selected by the importer, after duplicate-email aliases are assigned.
func (k *kratosImport) matchUsers(ctx context.Context, users []User, report Report) error {
	aliases := make(map[uuid.UUID]bool)
	for _, id := range report["user/duplicate_email_users"].AlteredIDs {
		aliases[id] = true
	}
	bound := make(map[uuid.UUID]bool, len(users))
	byEmail := make(map[string]*User, len(users))
	for i := range users {
		user := &users[i]
		if user.AuthenticationID != nil {
			bound[*user.AuthenticationID] = true
		} else if user.Email != "" && !aliases[user.ID] {
			byEmail[strings.ToLower(user.Email)] = user
		}
	}
	rows, err := k.Query(ctx, `SELECT id,COALESCE(traits->>'email','') FROM public.identities ORDER BY updated_at DESC,id`)
	if err != nil {
		return err
	}
	var id uuid.UUID
	var email string
	var linked []uuid.UUID
	if _, err := pgx.ForEachRow(rows, []any{&id, &email}, func() error {
		if bound[id] {
			return nil
		}
		email = strings.ToLower(email)
		if user := byEmail[email]; user != nil {
			identity := id
			user.AuthenticationID = &identity
			delete(byEmail, email)
			linked = append(linked, id)
		} else {
			k.orphans = append(k.orphans, id)
		}
		return nil
	}); err != nil {
		return err
	}
	report["kratos/identities_bound_by_email"] = Count{Written: int64(len(linked)), AlteredIDs: linked}
	return nil
}

func (k *kratosImport) deleteOrphans(ctx context.Context, report Report) error {
	rows, err := k.Query(ctx, `DELETE FROM public.identities WHERE id=ANY($1::uuid[]) RETURNING id`, k.orphans)
	if err != nil {
		return err
	}
	deleted, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	report["kratos/identities_deleted"] = Count{Written: int64(len(deleted)), AlteredIDs: deleted}
	return nil
}
