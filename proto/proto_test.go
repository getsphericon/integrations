package proto

import (
	"io/fs"
	"os"
	"slices"
	"testing"
	"testing/fstest"
)

func TestTheDigestTellsContractsApart(t *testing.T) {
	contract := func(executor string) fstest.MapFS {
		return fstest.MapFS{
			"integration/v1/executor.proto":  {Data: []byte(executor)},
			"integration/v1/warehouse.proto": {Data: []byte("message WarehouseRow {}")},
		}
	}
	const executor = "message Reception { bool won_deals = 8; }"
	renamed := contract(executor)
	renamed["integration/v1/feed.proto"] = renamed["integration/v1/warehouse.proto"]
	delete(renamed, "integration/v1/warehouse.proto")
	// The same contract twice, which has one digest.
	digests := []string{digest(contract(executor)), digest(contract(executor)), digest(renamed)}
	for _, other := range []string{
		"message Reception {}",
		"message Reception { bool won_deals = 3; }",
		"message Reception { bool won_deals = 8; } // Read by nobody.",
	} {
		digests = append(digests, digest(contract(other)))
	}
	slices.Sort(digests)
	if got := len(slices.Compact(digests)); got != 5 {
		t.Errorf("5 contracts have %d digests", got)
	}
}

func TestTheDigestIsOfEverySource(t *testing.T) {
	onDisk, err := fs.Glob(os.DirFS("."), "*/*/*.proto")
	if err != nil || len(onDisk) == 0 {
		t.Fatal(onDisk, err)
	}
	if err := fstest.TestFS(sources, onDisk...); err != nil {
		t.Error(err)
	}
}
