package store_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An agent's generation only grows (agent-state-authority.md, "One generation per launch").
func TestNextAgentGeneration_Grows(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	first, err := db.NextAgentGeneration("g1", "a1")
	require.NoError(t, err)
	assert.Equal(t, int64(1), first)
	second, err := db.NextAgentGeneration("g1", "a1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), second)

	other, err := db.NextAgentGeneration("g1", "a2")
	require.NoError(t, err)
	assert.Equal(t, int64(1), other, "each agent counts on its own")
}

func TestNextAgentGeneration_ConcurrentMintersGetDistinctGenerations(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	const minters = 20
	got := make(chan int64, minters)
	var wg sync.WaitGroup
	for i := 0; i < minters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gen, err := db.NextAgentGeneration("g1", "a1")
			assert.NoError(t, err)
			got <- gen
		}()
	}
	wg.Wait()
	close(got)
	seen := map[int64]bool{}
	for gen := range got {
		assert.False(t, seen[gen], "generation %d minted twice", gen)
		seen[gen] = true
	}
	assert.Len(t, seen, minters)
}

// The counter is deleted only with the guild.
func TestPurgeGuild_DeletesItsGenerations(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	newLaunchGuild(t, db, "g-purge")

	_, err := db.NextAgentGeneration("g-purge", "a1")
	require.NoError(t, err)
	guild, err := db.GetGuild("g-purge")
	require.NoError(t, err)
	require.NoError(t, db.PurgeGuild(guild))

	gen, err := db.NextAgentGeneration("g-purge", "a1")
	require.NoError(t, err)
	assert.Equal(t, int64(1), gen)
}
