# Benchmarks — Golars vs Polars

**Date:** December 10, 2026

## About This Comparison

[Polars](https://pola.rs) is one of the fastest DataFrame libraries available, built in Rust with extensive use of SIMD vectorization, multi-threaded execution, and memory-mapped I/O. It sets a high bar for performance in the data processing space.

Golars aims to bring similar DataFrame capabilities to Go. This benchmark comparison provides an honest look at where Golars stands relative to Polars, highlighting both strengths and areas where Polars' Rust implementation retains an advantage.

### Methodology

- All benchmarks run on the same machine in sequence with no other workloads
- Go benchmarks use `testing.B` with the standard `go test -bench` framework
- Python/Polars benchmarks use `time.perf_counter_ns()` with median-of-5 timing
- Each benchmark measures the same logical operation in both libraries
- Results reflect end-to-end wall-clock time including all allocations and setup
- The comparison uses the largest common scale for each benchmark (typically 100K, 1M, or 10M rows)

### Important Caveats

- **Creation benchmarks favor Go.** Go's `Series`/`DataFrame` constructors take ownership of pre-allocated slices (zero-copy), while Polars must copy data across the Python-Rust boundary. This is a fundamental API difference, not a performance comparison of the core engines.
- **Polars benefits from SIMD.** Rust's LLVM backend auto-vectorizes tight loops, giving Polars advantages on single-pass filtering and float64 radix sorting. Go's compiler does not auto-vectorize.
- **Polars uses chunked arrays.** Operations like vertical concatenation are O(1) in Polars (append a chunk reference) vs O(n) in Golars (must copy data). This is a fundamental architectural difference.
- **Python overhead varies.** Some Polars benchmarks include Python-to-Rust FFI overhead, which may add a small constant cost to operations that are otherwise instantaneous in Rust.

### Environment

| Component | Version |
|-----------|---------|
| Machine | Apple M1 Max (10 cores, ARM64) |
| Go | 1.27.4 darwin/arm64 |
| Python | 3.12.5 |
| Polars | 1.21.0 |
| Golars | latest (this repo) |

---

## Results

### Golars Wins

Operations where Golars is faster than Polars (excluding zero-copy creation benchmarks).

| Benchmark | Scale | Golars | Polars | Ratio | Notes |
|-----------|-------|--------|--------|-------|-------|
| DataFrame Select (3 of 100) | 10K | 287 ns | 15.4 us | **Go 53.8x** | Column reference slice |
| DataFrame Select (3 of 10) | 10K | 335 ns | 10.8 us | **Go 32.3x** | Column reference slice |
| Str ToUpper | 1M | 1.14 ms | 18.43 ms | **Go 16.2x** | Parallel ASCII byte-buffer pass |
| DataFrame Drop (3 of 10) | 10K | 618 ns | 9.0 us | **Go 14.5x** | Column reference slice |
| Rolling Mean (W100) | 1M | 458 us | 3.18 ms | **Go 6.9x** | Parallel sliding window, direct bitmap |
| Parquet Write | 100K | 872 us | 4.99 ms | **Go 5.7x** | Parallel column encoding, direct byte writes |
| Window Mean Over (5 grp) | 100K | 488 us | 2.74 ms | **Go 5.6x** | Parallel thread-local grouping + scatter |
| Rolling Sum (W100) | 1M | 454 us | 2.15 ms | **Go 4.7x** | Parallel sliding window, direct bitmap |
| CumSum | 10M | 7.41 ms | 33.35 ms | **Go 4.5x** | |
| Unique String | 1M | 1.32 ms | 5.46 ms | **Go 4.1x** | Parallel thread-local byte-slice hash set |
| Concat Horizontal | 100K | 245 ns | 959 ns | **Go 3.9x** | |
| Pivot (100 grp) | 10K | 948 us | 3.33 ms | **Go 3.5x** | Typed direct ID assignment & scatter |
| NUnique | 1M | 1.57 ms | 5.46 ms | **Go 3.5x** | Parallel thread-local byte-slice hash set |
| CumMax | 1M | 1.16 ms | 3.42 ms | **Go 2.9x** | |
| Window Sum Over (5 grp) | 100K | 491 us | 988 us | **Go 2.0x** | Parallel thread-local grouping + scatter |
| Join Inner 10% | 100K | 276 us | 533 us | **Go 1.9x** | Flat open-addressing hash table + parallel probe |
| Series Sum | 10M | 775 us | 1.45 ms | **Go 1.9x** | Parallel 4-way unrolled accumulators |
| Str Contains | 1M | 6.09 ms | 10.89 ms | **Go 1.8x** | |
| Series Mean | 10M | 830 us | 1.42 ms | **Go 1.7x** | Parallel 4-way unrolled accumulators |
| GroupBy MultiAgg (5 grp) | 100K | 467 us | 789 us | **Go 1.7x** | Parallel thread-local grouping + agg |
| Window Mean Over (100 grp) | 100K | 482 us | 780 us | **Go 1.6x** | Parallel thread-local grouping + scatter |
| Series Max | 10M | 903 us | 1.37 ms | **Go 1.5x** | Parallel 4-way unrolled accumulators |
| Lazy GroupBy+Agg | 100K | 405 us | 597 us | **Go 1.5x** | Parallel thread-local grouping + agg |
| Series Min | 10M | 968 us | 1.39 ms | **Go 1.4x** | Parallel 4-way unrolled accumulators |
| GroupBy 100 groups | 1M | 1.97 ms | 2.75 ms | **Go 1.4x** | Parallel thread-local grouping + agg |
| Parquet Read | 100K | 745 us | 991 us | **Go 1.3x** | Parallel column decode, zero-alloc StringArray |
| Filter Gt90pct | 1M | 189 us | 251 us | **Go 1.3x** | Sparse filter — few rows pass |
| CSV Write | 100K | 2.09 ms | 2.74 ms | **Go 1.3x** | Parallel chunked `strconv.Append*` formatting |
| Expr Str Contains | 100K | 926 us | 1.19 ms | **Go 1.3x** | |
| Join Inner 50% | 100K | 754 us | 901 us | **Go 1.2x** | Flat open-addressing hash table + parallel probe |
| Str Lengths | 1M | 3.38 ms | 3.94 ms | **Go 1.2x** | |
| GroupBy 10K groups | 1M | 4.61 ms | 5.32 ms | **Go 1.2x** | Parallel thread-local grouping + agg |
| Sort String | 1M | 9.24 ms | 10.58 ms | **Go 1.1x** | Parallel top-level MSD radix sort + prefix skip |
| Join Left 50% | 100K | 1.03 ms | 1.16 ms | **Go 1.1x** | Flat open-addressing hash table + parallel probe |
| GroupBy 5 groups | 1M | 2.04 ms | 2.28 ms | **Go 1.1x** | Parallel thread-local grouping + agg |
| Lazy Chain | 100K | 670 us | 697 us | **Go 1.0x** | |

### Near Parity

Operations where Polars is within 2x.

| Benchmark | Scale | Golars | Polars | Ratio |
|-----------|-------|--------|--------|-------|
| JSON Write | 10K | 1.03 ms | 1.01 ms | **1.02x** |
| Join Left 10% | 100K | 860 us | 821 us | **1.05x** |
| Expr Comparison | 1M | 447 us | 422 us | **1.06x** |
| Expr Arithmetic | 1M | 757 us | 696 us | **1.09x** |
| DataFrame Sort (SingleCol) | 1M | 5.34 ms | 4.85 ms | **1.10x** |
| SortBy MultiCol | 100K | 3.19 ms | 2.88 ms | **1.11x** |
| Unique Int64 | 1M | 897 us | 795 us | **1.13x** |
| JSON Read | 10K | 2.36 ms | 1.50 ms | **1.57x** |
| Filter Gt50pct | 1M | 493 us | 260 us | **1.90x** |

### Moderate Gaps

Operations where Polars is 2–3x faster.

| Benchmark | Scale | Golars | Polars | Ratio | Primary Cause |
|-----------|-------|--------|--------|-------|---------------|
| Sort Float64 (Desc) | 1M | 1.95 ms | 952 us | **2.04x** | SIMD-assisted sort |
| Sort Float64 (Asc) | 1M | 1.72 ms | 790 us | **2.17x** | SIMD-assisted sort |
| Lazy Filter+Sort | 1M | 3.60 ms | 1.64 ms | **2.20x** | Filter + float sort |
| Expr Conditional | 100K | 129 us | 49 us | **2.65x** | SIMD masked select |
| CSV Read | 100K | 2.78 ms | 1.05 ms | **2.66x** | SIMD newline/delimiter scan + float parser |
| Filter Expr Eval | 1M | 726 us | 254 us | **2.85x** | SIMD predicate + compact |

### Architectural Gaps (5x+)

| Benchmark | Scale | Golars | Polars | Ratio | Primary Cause |
|-----------|-------|--------|--------|-------|---------------|
| Concat Vertical | 100K | 354 us | 31 us | **11.3x** | Zero-copy chunk append vs contiguous data copy |

---

## Analysis

### Key Optimization Wins

- **Hash-based operations (GroupBy, Join, Unique, NUnique, Window, Pivot):** Replacing byte-by-byte FNV-1a and Go `map[uint64]*entry` pointers with word-level hashing, flat open-addressing hash tables (with 1-based zero-init sentinels), parallel thread-local aggregation, and 64-way parallel hash partitioning closed the 5–8x gaps and moved GroupBy, Inner/Left Join, String Unique, NUnique, Window, and Pivot ahead of Polars.
- **CSV & Parquet I/O:** Eliminating per-cell `fmt.Sprintf`, `binary.Write`, and intermediate `[][]string` allocations in favor of direct typed parallel byte-chunk parsing/formatting reduced CSV Write by ~10x, CSV Read by ~3.8x, Parquet Write by ~9.3x, and Parquet Read by ~2.9x.
- **Rolling, String & Numeric Kernels:** Parallel per-chunk sliding windows (no prefix-sum array), parallel ASCII byte-buffer case conversion (zero per-string allocations), 4-way unrolled accumulators for ARM64 instruction-level parallelism, parallel MSD string radix sort with shared-prefix skipping, parallel stable merge sort for multi-column `SortBy`, and parallel bitmap-guided filtering delivered 1.5x–40x speedups across the board.

### Remaining Gaps

Only one benchmark remains above 3x (`ConcatVertical`, due to contiguous vs. chunked array layout). The remaining 2–2.85x gaps (`CSV Read`, `Filter Expr Eval`, `Expr Conditional`, `Sort Float64`, `Lazy Filter+Sort`) are all memory-bandwidth or SIMD-dominated kernels where LLVM auto-vectorization retains a ~2x edge.

### Reproducing These Benchmarks

```bash
# Go benchmarks
cd bench
go test -bench=. -benchmem -count=3 -timeout 600s

# Polars benchmarks (requires Python 3.12+ and polars)
pip install polars
python3 bench_polars.py
```

Both benchmark suites are included in the `bench/` directory of this repository.
