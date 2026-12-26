package proxy

import "testing"

func TestLaxSpillTrigger_NonGoHeapAndGoMemLimitCap(t *testing.T) {
	t.Run("default_1536MiB_pod_with_490MiB_non_go_heap_parks_at_662MiB", func(t *testing.T) {
		lim := int64(1536) << 20
		gm := int64(1024) << 20
		b := resolveMockMemoryBudgetWith(
			"",
			func() (int64, string, bool) { return lim, "cgroup-v2", true },
			func() int64 { return gm },
			nil,
		)
		b.NonGoHeapBytes = int64(490) << 20
		got := b.LaxSpillTriggerBytes()
		want := scalePercent(lim, 75) - (int64(490) << 20)
		if got != want {
			t.Fatalf("1536MiB + 490MiB non-Go heap: got %d (%s), want %d (%s)", got, FormatMiB(got), want, FormatMiB(want))
		}
		if got != int64(662)<<20 {
			t.Fatalf("expected exactly 662 MiB trigger, got %s", FormatMiB(got))
		}
	})

	t.Run("f2_rows_1GiB_and_2400MiB_unchanged_with_small_non_go_heap", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			limMiB   int64
			gmMiB    int64
			nonGoMiB int64
		}{
			{"1GiB_with_15MiB_offheap", 1024, 700, 15},
			{"2400MiB_with_15MiB_offheap", 2400, 1680, 15},
		} {
			lim := tc.limMiB << 20
			gm := tc.gmMiB << 20
			b := resolveMockMemoryBudgetWith(
				"",
				func() (int64, string, bool) { return lim, "cgroup-v2", true },
				func() int64 { return gm },
				nil,
			)
			b.NonGoHeapBytes = tc.nonGoMiB << 20
			want := scalePercent(lim, 70)
			if got := b.LaxSpillTriggerBytes(); got != want {
				t.Fatalf("%s: got %d (%s), want %d (%s)", tc.name, got, FormatMiB(got), want, FormatMiB(want))
			}
		}
	})

	t.Run("non_go_heap_at_or_above_75_percent_clamps_to_1_byte_never_disables", func(t *testing.T) {
		lim := int64(1536) << 20
		b := resolveMockMemoryBudgetWith(
			"",
			func() (int64, string, bool) { return lim, "cgroup-v2", true },
			func() int64 { return int64(1024) << 20 },
			nil,
		)
		b.NonGoHeapBytes = int64(1200) << 20
		if got := b.LaxSpillTriggerBytes(); got != 1 {
			t.Fatalf("expected 1-byte immediate spill trigger when non-Go heap >= 75%%, got %d", got)
		}
	})

	t.Run("gomemlimit_above_90_percent_of_container_counts_as_unset", func(t *testing.T) {
		lim := int64(512) << 20
		// 1 GiB GOMEMLIMIT in 512 MiB container (> 90%) -> treated as unset (35%).
		bOver := resolveMockMemoryBudgetWith(
			"",
			func() (int64, string, bool) { return lim, "cgroup-v2", true },
			func() int64 { return int64(1024) << 20 },
			nil,
		)
		if bOver.HasEffectiveGoMemLimit() {
			t.Fatalf("GOMEMLIMIT=1GiB in 512MiB container must not count as effective")
		}
		if got, want := bOver.LaxSpillTriggerBytes(), scalePercent(lim, 35); got != want {
			t.Fatalf("512MiB with 1GiB GOMEMLIMIT: got %d (%s), want %d (%s)", got, FormatMiB(got), want, FormatMiB(want))
		}

		// 460 MiB GOMEMLIMIT in 512 MiB container (89.8% <= 90%) -> effective (50%).
		bOK := resolveMockMemoryBudgetWith(
			"",
			func() (int64, string, bool) { return lim, "cgroup-v2", true },
			func() int64 { return int64(460) << 20 },
			nil,
		)
		if !bOK.HasEffectiveGoMemLimit() {
			t.Fatalf("GOMEMLIMIT=460MiB in 512MiB container must count as effective")
		}
		if got, want := bOK.LaxSpillTriggerBytes(), scalePercent(lim, 50); got != want {
			t.Fatalf("512MiB with 460MiB GOMEMLIMIT: got %d (%s), want %d (%s)", got, FormatMiB(got), want, FormatMiB(want))
		}

		// 1024 MiB container with 950 MiB GOMEMLIMIT (> 90%) -> unset (35%).
		lim1G := int64(1024) << 20
		b1GOver := resolveMockMemoryBudgetWith(
			"",
			func() (int64, string, bool) { return lim1G, "cgroup-v2", true },
			func() int64 { return int64(950) << 20 },
			nil,
		)
		if b1GOver.HasEffectiveGoMemLimit() {
			t.Fatalf("GOMEMLIMIT=950MiB in 1024MiB container must not count as effective")
		}
		if got, want := b1GOver.LaxSpillTriggerBytes(), scalePercent(lim1G, 35); got != want {
			t.Fatalf("1024MiB with 950MiB GOMEMLIMIT: got %d (%s), want %d (%s)", got, FormatMiB(got), want, FormatMiB(want))
		}
		// Exact 90% boundary counts as effective; 90% + 1 byte counts as unset.
		exact90 := scalePercent(lim, 90)
		bAt90 := resolveMockMemoryBudgetWith(
			"",
			func() (int64, string, bool) { return lim, "cgroup-v2", true },
			func() int64 { return exact90 },
			nil,
		)
		if !bAt90.HasEffectiveGoMemLimit() {
			t.Fatalf("GOMEMLIMIT at exact 90%% (%d) must count as effective", exact90)
		}
		if got, want := bAt90.LaxSpillTriggerBytes(), scalePercent(lim, 50); got != want {
			t.Fatalf("at 90%%: got %d, want %d", got, want)
		}
		bOver90 := resolveMockMemoryBudgetWith(
			"",
			func() (int64, string, bool) { return lim, "cgroup-v2", true },
			func() int64 { return exact90 + 1 },
			nil,
		)
		if bOver90.HasEffectiveGoMemLimit() {
			t.Fatalf("GOMEMLIMIT at 90%%+1 (%d) must count as unset", exact90+1)
		}
		if got, want := bOver90.LaxSpillTriggerBytes(), scalePercent(lim, 35); got != want {
			t.Fatalf("at 90%%+1: got %d, want %d", got, want)
		}
	})

	t.Run("env_limit_inside_unbounded_or_larger_host_cgroup_ignores_host_working_set", func(t *testing.T) {
		t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "")
		t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "1073741824")
		b := ResolveMockMemoryBudget(nil)
		if b.InitialCgroupBytes == 0 || b.InitialCgroupBytes > b.ContainerBytes {
			if b.NonGoHeapBytes != 0 {
				t.Fatalf("NonGoHeapBytes must be 0 when cgroup is unbounded or larger than env limit, got %d", b.NonGoHeapBytes)
			}
		}
	})

	t.Run("computeNonGoHeapBytes", func(t *testing.T) {
		if got := computeNonGoHeapBytes(520<<20, 30<<20); got != 490<<20 {
			t.Fatalf("got %d, want 490 MiB", got)
		}
		if got := computeNonGoHeapBytes(30<<20, 50<<20); got != 0 {
			t.Fatalf("workingSet <= goResident must return 0, got %d", got)
		}
		if got := computeNonGoHeapBytes(0, 10<<20); got != 0 {
			t.Fatalf("zero workingSet must return 0, got %d", got)
		}
	})
}
