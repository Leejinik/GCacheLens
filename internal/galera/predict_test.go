package galera

import "testing"

func TestParseByteSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"128M", 128 * 1024 * 1024, true},
		{"1G", 1024 * 1024 * 1024, true},
		{"512K", 512 * 1024, true},
		{"134217728", 134217728, true},
		{" 256M ", 256 * 1024 * 1024, true},
		{"", 0, false},
		{"abc", 0, false},
	}
	for _, c := range cases {
		got, ok := parseByteSize(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("parseByteSize(%q) = %d,%v; want %d,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestParseGCacheOptions(t *testing.T) {
	raw := "base_dir = /data/mariadb-data; gcache.size = 256M; gcache.recover = yes; " +
		"gcache.keep_pages_size = 64M; gcache.page_size = 128M; foo = bar"
	g := parseGCacheOptions(raw)
	if g.SizeBytes != 256*1024*1024 || !g.SizeExplicit {
		t.Errorf("size = %d explicit=%v", g.SizeBytes, g.SizeExplicit)
	}
	if g.Recover != "yes" {
		t.Errorf("recover = %q", g.Recover)
	}
	if g.KeepPagesSize != 64*1024*1024 {
		t.Errorf("keep_pages = %d", g.KeepPagesSize)
	}
	if want := int64(256+64) * 1024 * 1024; g.EffectiveSizeBytes() != want {
		t.Errorf("effective = %d want %d", g.EffectiveSizeBytes(), want)
	}
}

func TestParseGCacheOptionsDefault(t *testing.T) {
	g := parseGCacheOptions("base_dir = /data; gcache.recover = no")
	if g.SizeExplicit {
		t.Error("expected size not explicit")
	}
	if g.SizeBytes != galeraDefaultGCacheBytes {
		t.Errorf("default size = %d", g.SizeBytes)
	}
}

func donorWithWindow(now, oldest int64, gcacheBytes int64) NodeStatus {
	return NodeStatus{
		Node:          "db_1",
		Reachable:     true,
		LastCommitted: now,
		CachedDownto:  oldest,
		GCache:        GCacheOptions{SizeBytes: gcacheBytes, SizeExplicit: true},
	}
}

func TestPredictIST(t *testing.T) {
	// victim well within the cached window → IST.
	d := donorWithWindow(1_000_000, 900_000, 128*1024*1024)
	v := Predict(PredictInput{
		Victim: "db_2", VictimSeqno: 999_000, PositionValid: true, Donor: d,
	})
	if v.Method != "IST" {
		t.Fatalf("want IST, got %s (%s)", v.Method, v.Reason)
	}
	if v.HeadroomSeqno <= 0 {
		t.Errorf("expected positive headroom, got %d", v.HeadroomSeqno)
	}
	if v.HeadroomBytes <= 0 {
		t.Errorf("expected positive headroom bytes, got %d", v.HeadroomBytes)
	}
}

func TestPredictSSTBelowWindow(t *testing.T) {
	// victim below cached_downto → donor cannot serve → SST.
	d := donorWithWindow(1_000_000, 900_000, 128*1024*1024)
	v := Predict(PredictInput{
		Victim: "db_2", VictimSeqno: 850_000, PositionValid: true, Donor: d,
	})
	if v.Method != "SST" {
		t.Fatalf("want SST, got %s", v.Method)
	}
}

func TestPredictSSTInvalidPosition(t *testing.T) {
	// even with a huge gcache, an invalid joiner position forces SST
	// (this models the current startup.sh seqno:0 reset).
	d := donorWithWindow(1_000_000, 0, 10*1024*1024*1024)
	v := Predict(PredictInput{
		Victim: "db_2", VictimSeqno: 999_999, PositionValid: false, Donor: d,
	})
	if v.Method != "SST" {
		t.Fatalf("want SST for invalid position, got %s", v.Method)
	}
}

func TestPredictSafetyGap(t *testing.T) {
	// right at the oldest edge, the 0.8% safety gap should tip it to SST.
	d := donorWithWindow(1_000_000, 900_000, 128*1024*1024)
	// window = 100_000; threshold = 900_000 + ceil(800) = 900_800
	v := Predict(PredictInput{
		Victim: "db_2", VictimSeqno: 900_500, PositionValid: true, Donor: d,
	})
	if v.Method != "SST" {
		t.Fatalf("want SST within safety gap, got %s (threshold %d)", v.Method, v.SafetyThreshold)
	}
}
