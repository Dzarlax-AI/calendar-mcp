//go:build integration

package storage

import "testing"

func TestSharedPublicationPostgres(t *testing.T) {
	exercisePublication(t, newAuthorityPostgresStore(t, 30))
}
func TestSharedPublicationMutationsPostgres(t *testing.T) {
	exercisePublicationMutations(t, newAuthorityPostgresStore(t, 30))
}
