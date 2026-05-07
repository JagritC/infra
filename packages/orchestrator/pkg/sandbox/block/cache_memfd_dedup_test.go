//go:build linux

package block

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"syscall"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// memfdFromBytes creates and mmaps a memfd populated with the given bytes.
// Used as the "current guest memory" source for NewCacheFromMemfdDedup tests.
func memfdFromBytes(t *testing.T, data []byte) *Memfd {
	t.Helper()

	fd, err := unix.MemfdCreate("dedup-test", 0)
	require.NoError(t, err)

	require.NoError(t, unix.Ftruncate(fd, int64(len(data))))
	if len(data) > 0 {
		_, err = syscall.Pwrite(fd, data, 0)
		require.NoError(t, err)
	}

	memfd := NewFromFd(fd, len(data))
	t.Cleanup(func() { _ = memfd.Close() })

	return memfd
}

// rangesFromDirty turns a block-granular dirty bitmap into the []Range slice
// expected by NewCacheFromMemfdDedup.
func rangesFromDirty(dirty *roaring.Bitmap, blockSize int64) []Range {
	var ranges []Range
	for r := range BitsetRanges(dirty, blockSize) {
		ranges = append(ranges, r)
	}

	return ranges
}

func TestNewCacheFromMemfdDedup_AllPagesUnchanged(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(4 * header.PageSize) // 16 KiB
		totalSize = blockSize * 4
	)

	data := make([]byte, totalSize)
	_, err := rand.Read(data)
	require.NoError(t, err)

	dirty := allBlocksDirty(uint32(totalSize / blockSize))
	memfd := memfdFromBytes(t, data)

	cache, diffMeta, err := NewCacheFromMemfdDedup(
		t.Context(),
		&fakeOriginalDevice{data: data, blockSize: blockSize},
		blockSize,
		t.TempDir()+"/dedup",
		memfd,
		rangesFromDirty(dirty, blockSize),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	size, err := cache.Size()
	require.NoError(t, err)
	require.EqualValues(t, 0, size, "no pages differ from base — dedup cache must be empty")

	require.EqualValues(t, 0, diffMeta.Dirty.GetCardinality())
	require.EqualValues(t, 0, diffMeta.Empty.GetCardinality())
	require.EqualValues(t, header.PageSize, diffMeta.BlockSize)
}

func TestNewCacheFromMemfdDedup_AllPagesDiffer(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(4 * header.PageSize)
		pageSize  = int64(header.PageSize)
		totalSize = blockSize * 2 // 8 pages
	)

	srcData := make([]byte, totalSize)
	_, err := rand.Read(srcData)
	require.NoError(t, err)
	origData := make([]byte, totalSize) // all zeros — every page differs

	dirty := allBlocksDirty(uint32(totalSize / blockSize))
	memfd := memfdFromBytes(t, srcData)

	cache, diffMeta, err := NewCacheFromMemfdDedup(
		t.Context(),
		&fakeOriginalDevice{data: origData, blockSize: blockSize},
		blockSize,
		t.TempDir()+"/dedup",
		memfd,
		rangesFromDirty(dirty, blockSize),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	numPages := totalSize / pageSize
	require.EqualValues(t, numPages, diffMeta.Dirty.GetCardinality())
	require.EqualValues(t, header.PageSize, diffMeta.BlockSize)

	// Every page i must be at packed offset i*pageSize and equal srcData's page i.
	for i := range numPages {
		got := make([]byte, pageSize)
		n, err := cache.ReadAt(got, i*pageSize)
		require.NoError(t, err)
		require.Equal(t, int(pageSize), n)
		require.Equal(t, srcData[i*pageSize:(i+1)*pageSize], got, "page %d", i)
	}
}

func TestNewCacheFromMemfdDedup_MixedPages(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(4 * header.PageSize)
		pageSize  = int64(header.PageSize)
		totalSize = blockSize * 3 // 12 pages across 3 blocks
	)

	origData := make([]byte, totalSize)
	_, err := rand.Read(origData)
	require.NoError(t, err)

	srcData := make([]byte, totalSize)
	copy(srcData, origData)

	differingPage2 := bytes.Repeat([]byte{0xAA}, int(pageSize))
	differingPage7 := bytes.Repeat([]byte{0xBB}, int(pageSize))
	copy(srcData[2*pageSize:], differingPage2)
	copy(srcData[7*pageSize:], differingPage7)

	dirty := allBlocksDirty(uint32(totalSize / blockSize))
	memfd := memfdFromBytes(t, srcData)

	cache, diffMeta, err := NewCacheFromMemfdDedup(
		t.Context(),
		&fakeOriginalDevice{data: origData, blockSize: blockSize},
		blockSize,
		t.TempDir()+"/dedup",
		memfd,
		rangesFromDirty(dirty, blockSize),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	require.EqualValues(t, 2, diffMeta.Dirty.GetCardinality())
	require.True(t, diffMeta.Dirty.Contains(2))
	require.True(t, diffMeta.Dirty.Contains(7))

	got := make([]byte, pageSize)
	_, err = cache.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, differingPage2, got)

	_, err = cache.ReadAt(got, pageSize)
	require.NoError(t, err)
	require.Equal(t, differingPage7, got)
}

// Pages 1, 2 of one block differ; pages 0, 3 match. Verifies that within a
// single Range entry, the packed output preserves ascending page order.
func TestNewCacheFromMemfdDedup_InteriorMultiPageRun(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(4 * header.PageSize)
		pageSize  = int64(header.PageSize)
		totalSize = blockSize
	)

	origData := make([]byte, totalSize)
	_, err := rand.Read(origData)
	require.NoError(t, err)
	srcData := make([]byte, totalSize)
	copy(srcData, origData)

	page1 := bytes.Repeat([]byte{0xE1}, int(pageSize))
	page2 := bytes.Repeat([]byte{0xE2}, int(pageSize))
	copy(srcData[1*pageSize:], page1)
	copy(srcData[2*pageSize:], page2)

	dirty := roaring.New()
	dirty.Add(0)

	cache, diffMeta, err := NewCacheFromMemfdDedup(
		t.Context(),
		&fakeOriginalDevice{data: origData, blockSize: blockSize},
		blockSize,
		t.TempDir()+"/dedup",
		memfdFromBytes(t, srcData),
		rangesFromDirty(dirty, blockSize),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	require.EqualValues(t, 2, diffMeta.Dirty.GetCardinality())
	require.True(t, diffMeta.Dirty.Contains(1))
	require.True(t, diffMeta.Dirty.Contains(2))

	got := make([]byte, pageSize)
	_, err = cache.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, page1, got)

	_, err = cache.ReadAt(got, pageSize)
	require.NoError(t, err)
	require.Equal(t, page2, got)
}

// Regression: BitsetRanges merges contiguous bits into one Range, so the
// dedup loop must iterate r.Size, not blockSize.
func TestNewCacheFromMemfdDedup_ContiguousDirtyBlocks(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(4 * header.PageSize)
		pageSize  = int64(header.PageSize)
		totalSize = blockSize * 5 // 20 pages
	)

	origData := make([]byte, totalSize)
	_, err := rand.Read(origData)
	require.NoError(t, err)
	srcData := make([]byte, totalSize)
	copy(srcData, origData)

	page4 := bytes.Repeat([]byte{0xA1}, int(pageSize))
	page9 := bytes.Repeat([]byte{0xA2}, int(pageSize))
	page14 := bytes.Repeat([]byte{0xA3}, int(pageSize))
	copy(srcData[4*pageSize:], page4)   // block 1
	copy(srcData[9*pageSize:], page9)   // block 2
	copy(srcData[14*pageSize:], page14) // block 3

	// Dirty blocks 1, 2, 3 — BitsetRanges merges them into a single 3-block Range.
	dirty := roaring.New()
	dirty.Add(1)
	dirty.Add(2)
	dirty.Add(3)

	cache, diffMeta, err := NewCacheFromMemfdDedup(
		t.Context(),
		&fakeOriginalDevice{data: origData, blockSize: blockSize},
		blockSize,
		t.TempDir()+"/dedup",
		memfdFromBytes(t, srcData),
		rangesFromDirty(dirty, blockSize),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	require.EqualValues(t, 3, diffMeta.Dirty.GetCardinality())
	require.True(t, diffMeta.Dirty.Contains(4))
	require.True(t, diffMeta.Dirty.Contains(9))
	require.True(t, diffMeta.Dirty.Contains(14))

	cases := []struct {
		offset int64
		want   []byte
	}{
		{0, page4},
		{pageSize, page9},
		{2 * pageSize, page14},
	}
	for _, tc := range cases {
		got := make([]byte, pageSize)
		_, err := cache.ReadAt(got, tc.offset)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "page at offset %d", tc.offset)
	}
}

// Regression: cacheOffset / writeOffset must advance correctly across
// independent Range entries.
func TestNewCacheFromMemfdDedup_NonContiguousDirtyBlocks(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(4 * header.PageSize)
		pageSize  = int64(header.PageSize)
		totalSize = blockSize * 6 // 24 pages
	)

	origData := make([]byte, totalSize)
	_, err := rand.Read(origData)
	require.NoError(t, err)
	srcData := make([]byte, totalSize)
	copy(srcData, origData)

	p1 := bytes.Repeat([]byte{0xC1}, int(pageSize))
	p13 := bytes.Repeat([]byte{0xC2}, int(pageSize))
	p21 := bytes.Repeat([]byte{0xC3}, int(pageSize))
	copy(srcData[1*pageSize:], p1)   // block 0
	copy(srcData[13*pageSize:], p13) // block 3
	copy(srcData[21*pageSize:], p21) // block 5

	dirty := roaring.New()
	dirty.Add(0)
	dirty.Add(3)
	dirty.Add(5)

	cache, diffMeta, err := NewCacheFromMemfdDedup(
		t.Context(),
		&fakeOriginalDevice{data: origData, blockSize: blockSize},
		blockSize,
		t.TempDir()+"/dedup",
		memfdFromBytes(t, srcData),
		rangesFromDirty(dirty, blockSize),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	require.EqualValues(t, 3, diffMeta.Dirty.GetCardinality())
	require.True(t, diffMeta.Dirty.Contains(1))
	require.True(t, diffMeta.Dirty.Contains(13))
	require.True(t, diffMeta.Dirty.Contains(21))

	cases := []struct {
		offset int64
		want   []byte
	}{
		{0, p1},
		{pageSize, p13},
		{2 * pageSize, p21},
	}
	for _, tc := range cases {
		got := make([]byte, pageSize)
		_, err := cache.ReadAt(got, tc.offset)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "page at offset %d", tc.offset)
	}
}

func TestNewCacheFromMemfdDedup_EmptyRanges(t *testing.T) {
	t.Parallel()

	const totalSize = int64(4 * header.PageSize)

	data := make([]byte, totalSize)

	cache, diffMeta, err := NewCacheFromMemfdDedup(
		t.Context(),
		&fakeOriginalDevice{data: data, blockSize: header.PageSize},
		header.PageSize,
		t.TempDir()+"/dedup",
		memfdFromBytes(t, data),
		nil,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	size, err := cache.Size()
	require.NoError(t, err)
	require.EqualValues(t, 0, size)
	require.EqualValues(t, 0, diffMeta.Dirty.GetCardinality())
	require.EqualValues(t, 0, diffMeta.Empty.GetCardinality())
}

// Last page of memory is the only one that differs — guards against off-by-one
// in the pageIdx calculation and bounds-check in memfd.Slice.
func TestNewCacheFromMemfdDedup_LastPageBoundary(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(4 * header.PageSize)
		pageSize  = int64(header.PageSize)
		totalSize = blockSize * 2 // 8 pages, last page index = 7
	)

	origData := make([]byte, totalSize)
	_, err := rand.Read(origData)
	require.NoError(t, err)
	srcData := make([]byte, totalSize)
	copy(srcData, origData)

	differing := bytes.Repeat([]byte{0xEE}, int(pageSize))
	copy(srcData[7*pageSize:], differing)

	// Only the second block (containing page 7) is dirty.
	dirty := roaring.New()
	dirty.Add(1)

	cache, diffMeta, err := NewCacheFromMemfdDedup(
		t.Context(),
		&fakeOriginalDevice{data: origData, blockSize: blockSize},
		blockSize,
		t.TempDir()+"/dedup",
		memfdFromBytes(t, srcData),
		rangesFromDirty(dirty, blockSize),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	require.EqualValues(t, 1, diffMeta.Dirty.GetCardinality())
	require.True(t, diffMeta.Dirty.Contains(7), "last page must be in Dirty")

	got := make([]byte, pageSize)
	_, err = cache.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, differing, got)
}

func TestNewCacheFromMemfdDedup_OriginalMemfileReadError(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(4 * header.PageSize)
		totalSize = blockSize * 2
	)

	data := make([]byte, totalSize)
	_, err := rand.Read(data)
	require.NoError(t, err)

	dirty := allBlocksDirty(uint32(totalSize / blockSize))
	sentinel := errors.New("read failed")

	_, _, err = NewCacheFromMemfdDedup(
		t.Context(),
		&erroringOriginalDevice{
			fakeOriginalDevice: &fakeOriginalDevice{data: data, blockSize: blockSize},
			err:                sentinel,
		},
		blockSize,
		t.TempDir()+"/dedup",
		memfdFromBytes(t, data),
		rangesFromDirty(dirty, blockSize),
	)
	require.ErrorIs(t, err, sentinel)
}

func TestNewCacheFromMemfdDedup_ContextCancellation(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(4 * header.PageSize)
		totalSize = blockSize * 8
	)

	data := make([]byte, totalSize)
	_, err := rand.Read(data)
	require.NoError(t, err)

	dirty := allBlocksDirty(uint32(totalSize / blockSize))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err = NewCacheFromMemfdDedup(
		ctx,
		&fakeOriginalDevice{data: data, blockSize: blockSize},
		blockSize,
		t.TempDir()+"/dedup",
		memfdFromBytes(t, data),
		rangesFromDirty(dirty, blockSize),
	)
	require.ErrorIs(t, err, context.Canceled)
}
