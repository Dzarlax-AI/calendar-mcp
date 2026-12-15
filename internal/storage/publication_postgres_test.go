//go:build integration

package storage

import "testing"

func TestInvitationSnapshotPostgres(t *testing.T) {
	exerciseInvitationSnapshot(t, newAuthorityPostgresStore(t, 30))
}

func TestSharedPublicationPostgres(t *testing.T) {
	exercisePublication(t, newAuthorityPostgresStore(t, 30))
}
func TestSharedPublicationMutationsPostgres(t *testing.T) {
	exercisePublicationMutations(t, newAuthorityPostgresStore(t, 30))
}
