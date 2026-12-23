package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Without durable progress the driver helpers must reproduce the legacy
// behaviour: nothing restored, nothing skipped, no deferred lock.
func TestWikiProgressDriverHelpersOnNilBatch(t *testing.T) {
	var progress *wikiProgressBatch
	ops := []WikiPendingOp{
		{dbID: 1, Op: WikiOpIngest},
		{dbID: 2, Op: WikiOpRetract},
	}

	ranMap, restored := progress.mapRoundStatus(ops)
	require.False(t, ranMap)
	require.Empty(t, restored)

	ranIngestMap, needsTaxonomy := progress.taxonomyWork(ops)
	require.False(t, ranIngestMap)
	require.False(t, needsTaxonomy)

	require.Equal(t, 3, progress.taxonomyDivisor(false, ops))
	require.Equal(t, 3, progress.taxonomyDivisor(true, ops))
	require.False(t, progress.deferredLock())
	require.False(t, progress.restored(ops[0]))
}
