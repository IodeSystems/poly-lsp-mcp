package mcp

import "testing"

func mustRegions(t *testing.T, src string) []conflictRegion {
	t.Helper()
	rs := parseConflicts([]byte(src))
	if len(rs) == 0 {
		t.Fatalf("fixture drift: no conflict regions parsed from:\n%s", src)
	}
	return rs
}

func wantReconLine(t *testing.T, rs []conflictRegion, side string, recon, want int) {
	t.Helper()
	got, ok := reconLineToDisk(rs, side, recon)
	if !ok || got != want {
		t.Errorf("reconLineToDisk(%s, %d) = %d,%v; want %d,true", side, recon, got, ok, want)
	}
}

func wantDiskLine(t *testing.T, rs []conflictRegion, side string, disk, want int) {
	t.Helper()
	got, ok := diskLineToRecon(rs, side, disk)
	if !ok || got != want {
		t.Errorf("diskLineToRecon(%s, %d) = %d,%v; want %d,true", side, disk, got, ok, want)
	}
}

func wantNoDiskLine(t *testing.T, rs []conflictRegion, side string, disk int) {
	t.Helper()
	if got, ok := diskLineToRecon(rs, side, disk); ok {
		t.Errorf("diskLineToRecon(%s, %d) = %d,true; want no recon counterpart", side, disk, got)
	}
}

func wantSpan(t *testing.T, rs []conflictRegion, side string, start, end int, want [2]int) {
	t.Helper()
	got, ok := reconSpanToDisk(rs, side, start, end)
	if !ok || got != want {
		t.Errorf("reconSpanToDisk(%s, %d-%d) = %v,%v; want %v,true", side, start, end, got, ok, want)
	}
}

func wantNoSpan(t *testing.T, rs []conflictRegion, side string, start, end int) {
	t.Helper()
	if got, ok := reconSpanToDisk(rs, side, start, end); ok {
		t.Errorf("reconSpanToDisk(%s, %d-%d) = %v,true; want no mapping", side, start, end, got)
	}
}

// No regions: the reconstruction is the file, so the map is the identity.
func TestReconLineMapIdentityWithoutConflicts(t *testing.T) {
	wantReconLine(t, nil, "mine", 1, 1)
	wantReconLine(t, nil, "theirs", 5, 5)
	wantDiskLine(t, nil, "mine", 7, 7)
	wantSpan(t, nil, "theirs", 2, 4, [2]int{2, 4})
}

// A symbol wholly inside one region maps onto that side's own disk lines —
// the subspan, not the whole side, and not the markers around it.
func TestReconSpanToDisk_InsideOneRegion(t *testing.T) {
	rs := mustRegions(t, "package m\n\n<<<<<<< HEAD\nfunc Mine1() {}\nfunc Mine2() {}\n=======\nfunc Theirs1() {}\n>>>>>>> b\n\nfunc After() {}\n")
	if len(rs) != 1 || rs[0].at != [2]int{3, 8} || rs[0].ours.at != [2]int{4, 5} || rs[0].theirs.at != [2]int{7, 7} {
		t.Fatalf("fixture drift: regions=%+v", rs)
	}
	// Mine reconstruction: 3=Mine1, 4=Mine2, 5=blank, 6=After.
	wantSpan(t, rs, "mine", 3, 4, [2]int{4, 5}) // whole side
	wantSpan(t, rs, "mine", 4, 4, [2]int{5, 5}) // subspan: not the whole side
	wantSpan(t, rs, "mine", 3, 3, [2]int{4, 4})
	// Theirs reconstruction: 3=Theirs1, 4=blank, 5=After.
	wantSpan(t, rs, "theirs", 3, 3, [2]int{7, 7})
	wantReconLine(t, rs, "theirs", 4, 9)
	wantReconLine(t, rs, "theirs", 5, 10)
}

// One region: lines before it are unshifted, lines after it shift by
// sideLen-diskLen, and the inverse refuses markers and the other side.
func TestReconLineMapOneRegion(t *testing.T) {
	rs := mustRegions(t, "package m\n\nfunc A() {}\n<<<<<<< HEAD\nfunc MineOnly() {}\n=======\nfunc TheirsOnly() {}\n>>>>>>> branch\n\nfunc B() {}\n")
	if len(rs) != 1 || rs[0].at != [2]int{4, 8} {
		t.Fatalf("fixture drift: regions=%+v", rs)
	}
	// Both reconstructions: 1-3 common, 4=side line, 5=blank, 6=B.
	for _, side := range []string{"mine", "theirs"} {
		wantReconLine(t, rs, side, 3, 3)
		wantReconLine(t, rs, side, 5, 9)
		wantReconLine(t, rs, side, 6, 10)
	}
	wantReconLine(t, rs, "mine", 4, 5)
	wantReconLine(t, rs, "theirs", 4, 7)
	wantDiskLine(t, rs, "mine", 5, 4)
	wantDiskLine(t, rs, "theirs", 7, 4)
	wantDiskLine(t, rs, "mine", 9, 5)
	wantNoDiskLine(t, rs, "mine", 4)   // opener marker
	wantNoDiskLine(t, rs, "mine", 6)   // split marker
	wantNoDiskLine(t, rs, "mine", 8)   // closer marker
	wantNoDiskLine(t, rs, "mine", 7)   // theirs' line, not mine's
	wantNoDiskLine(t, rs, "theirs", 5) // mine's line, not theirs'
}

// Two regions: the delta accumulates, and a span touching both regions
// gets the outer disk range covering both marker blocks.
func TestReconSpanToDisk_SpanningTwoRegions(t *testing.T) {
	rs := mustRegions(t, "package m\n\n<<<<<<< HEAD\nfunc M1() {}\n=======\nfunc T1() {}\n>>>>>>> b1\n\nfunc Mid() {}\n\n<<<<<<< HEAD\nfunc M2() {}\n=======\nfunc T2() {}\n>>>>>>> b2\n\nfunc After() {}\n")
	if len(rs) != 2 || rs[0].at != [2]int{3, 7} || rs[1].at != [2]int{11, 15} {
		t.Fatalf("fixture drift: regions=%+v", rs)
	}
	// Mine reconstruction: 3=M1, 4=blank, 5=Mid, 6=blank, 7=M2, 8=blank, 9=After.
	wantReconLine(t, rs, "mine", 3, 4)
	wantReconLine(t, rs, "mine", 5, 9) // shifted by the first region only
	wantReconLine(t, rs, "mine", 7, 12)
	wantReconLine(t, rs, "mine", 9, 17)          // shifted by both
	wantSpan(t, rs, "mine", 3, 7, [2]int{3, 15}) // spans two: outer range
	wantSpan(t, rs, "mine", 1, 9, [2]int{1, 17}) // whole file keeps its ends
	wantSpan(t, rs, "mine", 3, 5, [2]int{4, 9})  // one region plus the tail after it
	wantSpan(t, rs, "mine", 5, 7, [2]int{9, 12})
	wantSpan(t, rs, "theirs", 3, 7, [2]int{3, 15})
	wantDiskLine(t, rs, "mine", 12, 7)
	wantDiskLine(t, rs, "theirs", 14, 7)
}

// An empty side contributes no recon lines inside its region: the
// following lines shift straight past the whole marker block.
func TestReconSpanToDisk_EmptySide(t *testing.T) {
	rs := mustRegions(t, "package m\n\n<<<<<<< HEAD\nfunc Mine() {}\n=======\n>>>>>>> b\n\nfunc After() {}\n")
	if len(rs) != 1 || rs[0].theirs.at != [2]int{0, 0} {
		t.Fatalf("fixture drift: regions=%+v", rs)
	}
	// Theirs reconstruction: 1,2 common, 3=blank(disk 7), 4=After(disk 8).
	wantReconLine(t, rs, "theirs", 3, 7)
	wantReconLine(t, rs, "theirs", 4, 8)
	wantSpan(t, rs, "theirs", 3, 4, [2]int{7, 8})
	wantSpan(t, rs, "theirs", 1, 4, [2]int{1, 8})
	wantNoDiskLine(t, rs, "theirs", 4) // mine's line
	wantNoDiskLine(t, rs, "theirs", 3) // opener
	wantNoDiskLine(t, rs, "theirs", 5) // split
	wantDiskLine(t, rs, "theirs", 7, 3)
	// Mine keeps its line; the rest shift by one less than theirs.
	wantReconLine(t, rs, "mine", 3, 4)
	wantReconLine(t, rs, "mine", 5, 8)
	wantSpan(t, rs, "mine", 3, 3, [2]int{4, 4})
}

// Diff3: base is a third side with its own disk lines, and theirs maps
// past the base block. Without a base block, "base" is the empty side.
func TestReconSpanToDisk_TheirsAndDiff3Base(t *testing.T) {
	rs := mustRegions(t, "package m\n\n<<<<<<< HEAD\nfunc Mine() {}\n||||||| base\nfunc Base() {}\n=======\nfunc Theirs() {}\n>>>>>>> b\n\nfunc After() {}\n")
	if len(rs) != 1 || rs[0].base == nil || rs[0].base.at != [2]int{6, 6} || rs[0].at != [2]int{3, 9} {
		t.Fatalf("fixture drift: regions=%+v", rs)
	}
	// Each reconstruction: 1,2 common, 3=side line, 4=blank(disk 10), 5=After(disk 11).
	wantSpan(t, rs, "mine", 3, 3, [2]int{4, 4})
	wantSpan(t, rs, "base", 3, 3, [2]int{6, 6})
	wantSpan(t, rs, "theirs", 3, 3, [2]int{8, 8})
	wantReconLine(t, rs, "base", 4, 10)
	wantReconLine(t, rs, "theirs", 5, 11)
	wantDiskLine(t, rs, "base", 6, 3)
	wantDiskLine(t, rs, "theirs", 8, 3)
	wantNoDiskLine(t, rs, "base", 8)   // theirs' line
	wantNoDiskLine(t, rs, "theirs", 6) // base's line
	wantNoDiskLine(t, rs, "theirs", 5) // base marker

	// No diff3 ancestor: base reconstructs as an empty side (delta -5).
	plain := mustRegions(t, "package m\n\nfunc A() {}\n<<<<<<< HEAD\nfunc MineOnly() {}\n=======\nfunc TheirsOnly() {}\n>>>>>>> branch\n\nfunc B() {}\n")
	if plain[0].base != nil {
		t.Fatalf("fixture drift: plain region unexpectedly has a base: %+v", plain[0])
	}
	wantReconLine(t, plain, "base", 4, 9)
	wantReconLine(t, plain, "base", 5, 10)
	wantSpan(t, plain, "base", 4, 4, [2]int{9, 9})
	wantNoDiskLine(t, plain, "base", 5)
}

// The two directions are exact inverses on every line that has a
// counterpart, and bad inputs are refused rather than silently mapped.
func TestReconLineMapRoundTripAndInvalid(t *testing.T) {
	rs := mustRegions(t, "package m\n\n<<<<<<< HEAD\nfunc M1() {}\n=======\nfunc T1() {}\n>>>>>>> b1\n\nfunc Mid() {}\n\n<<<<<<< HEAD\nfunc M2() {}\n=======\nfunc T2() {}\n>>>>>>> b2\n\nfunc After() {}\n")
	for _, side := range []string{"mine", "theirs", "base"} {
		// Mine/theirs reconstructions have 9 lines; base has 5 (both empty).
		limit := 9
		if side == "base" {
			limit = 5
		}
		for recon := 1; recon <= limit; recon++ {
			disk, ok := reconLineToDisk(rs, side, recon)
			if !ok {
				t.Errorf("reconLineToDisk(%s, %d) refused a valid line", side, recon)
				continue
			}
			if back, ok := diskLineToRecon(rs, side, disk); !ok || back != recon {
				t.Errorf("round trip %s recon %d -> disk %d -> %d,%v", side, recon, disk, back, ok)
			}
		}
		for disk := 1; disk <= 17; disk++ {
			if recon, ok := diskLineToRecon(rs, side, disk); ok {
				if back, ok := reconLineToDisk(rs, side, recon); !ok || back != disk {
					t.Errorf("round trip %s disk %d -> recon %d -> %d,%v", side, disk, recon, back, ok)
				}
			}
		}
	}
	if _, ok := reconLineToDisk(rs, "mine", 0); ok {
		t.Error("reconLineToDisk(_, 0) must be refused")
	}
	if _, ok := diskLineToRecon(rs, "mine", -1); ok {
		t.Error("diskLineToRecon(_, -1) must be refused")
	}
	if _, ok := reconLineToDisk(rs, "ours", 1); ok {
		t.Error("reconLineToDisk with an unknown side must be refused")
	}
	wantNoSpan(t, rs, "mine", 0, 3)
	wantNoSpan(t, rs, "mine", 5, 4)
	wantNoSpan(t, rs, "nope", 1, 2)
}
