//go:build linux

package term

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

const shmRootDir = "/dev/shm"

var globalSHMSeq atomic.Uint64

func nextProbeSHMName() string {
	return fmt.Sprintf("/tb-%d-q%d", os.Getpid(), globalSHMSeq.Add(1))
}

type SHMBuffer struct {
	mu     sync.Mutex
	name   string
	path   string
	data   []byte
	closed bool
}

func NewSHMBuffer(name string, size int) (*SHMBuffer, error) {
	if size <= 0 {
		return nil, fmt.Errorf("term: invalid shm size %d", size)
	}
	baseName, err := normalizeSHMBaseName(name)
	if err != nil {
		return nil, err
	}

	shmPath := filepath.Join(shmRootDir, baseName)
	data, err := createAndMapSHM(shmPath, size)
	if err != nil {
		return nil, err
	}

	return &SHMBuffer{
		name: "/" + baseName,
		path: shmPath,
		data: data,
	}, nil
}

func (b *SHMBuffer) Name() string {
	return b.name
}

func (b *SHMBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data
}

func (b *SHMBuffer) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	data := b.data
	shmPath := b.path
	b.data = nil
	b.mu.Unlock()

	return closeMappedFile(b.name, shmPath, data)
}

type shmSlot struct {
	backingPath   string
	publishedPath string
	data          []byte
}

func (s *shmSlot) close() error {
	var errs []error
	if err := removeIfExists(s.publishedPath); err != nil {
		errs = append(errs, err)
	}
	s.publishedPath = ""
	if err := closeMappedFile(s.backingPath, s.backingPath, s.data); err != nil {
		errs = append(errs, err)
	}
	s.backingPath = ""
	s.data = nil
	return errors.Join(errs...)
}

type SHMPool struct {
	mu        sync.Mutex
	prefix    string
	slotCount int
	slotSize  int
	slots     []*shmSlot
	cursor    int
	frameSeq  uint64
	closed    bool
}

func NewSHMPool(slotCount, slotSize int) (*SHMPool, error) {
	if slotCount <= 0 {
		slotCount = defaultSHMSlots
	}
	if slotSize <= 0 {
		return nil, fmt.Errorf("term: invalid shm pool slot size %d", slotSize)
	}

	poolID := globalSHMSeq.Add(1)
	p := &SHMPool{
		prefix:    fmt.Sprintf("tb-%d-%d", os.Getpid(), poolID),
		slotCount: slotCount,
	}
	if err := p.allocateSlotsLocked(slotSize); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *SHMPool) Prefix() string {
	return p.prefix
}

func (p *SHMPool) WriteFrame(data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("term: empty shm frame")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return "", errors.New("term: shm pool closed")
	}
	if len(data) != p.slotSize {
		if err := p.allocateSlotsLocked(len(data)); err != nil {
			return "", err
		}
	}

	slot := p.slots[p.cursor]
	p.cursor = (p.cursor + 1) % len(p.slots)

	if err := removeIfExists(slot.publishedPath); err != nil {
		return "", fmt.Errorf("term: cleanup stale shm %s: %w", slot.publishedPath, err)
	}
	slot.publishedPath = ""

	copy(slot.data, data)

	p.frameSeq++
	pubBase := fmt.Sprintf("%s-%d", p.prefix, p.frameSeq)
	pubPath := filepath.Join(shmRootDir, pubBase)
	if err := os.Link(slot.backingPath, pubPath); err != nil {
		return "", fmt.Errorf("term: publish shm frame %s: %w", pubBase, err)
	}
	slot.publishedPath = pubPath
	return "/" + pubBase, nil
}

func (p *SHMPool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	slots := p.slots
	p.slots = nil
	p.slotSize = 0
	p.mu.Unlock()

	return closeSHMSlots(slots)
}

func (p *SHMPool) allocateSlotsLocked(slotSize int) error {
	oldSlots := p.slots
	p.slots = nil
	p.slotSize = 0
	p.cursor = 0
	if err := closeSHMSlots(oldSlots); err != nil {
		return err
	}

	gen := globalSHMSeq.Add(1)
	slots := make([]*shmSlot, 0, p.slotCount)
	for i := range p.slotCount {
		backingName := fmt.Sprintf(".%s-g%d-s%d", p.prefix, gen, i)
		backingPath := filepath.Join(shmRootDir, backingName)
		mapped, err := createAndMapSHM(backingPath, slotSize)
		if err != nil {
			_ = closeSHMSlots(slots)
			return err
		}
		slots = append(slots, &shmSlot{
			backingPath: backingPath,
			data:        mapped,
		})
	}
	p.slots = slots
	p.slotSize = slotSize
	return nil
}

func closeSHMSlots(slots []*shmSlot) error {
	var errs []error
	for _, slot := range slots {
		if err := slot.close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func normalizeSHMBaseName(name string) (string, error) {
	trimmed := strings.TrimPrefix(name, "/")
	if trimmed == "" || trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "/") {
		return "", fmt.Errorf("term: invalid shm name %q", name)
	}
	return trimmed, nil
}

func createAndMapSHM(shmPath string, size int) ([]byte, error) {
	f, err := os.OpenFile(shmPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("term: create shm %s: %w", shmPath, err)
	}
	if err := f.Truncate(int64(size)); err != nil {
		_ = f.Close()
		_ = os.Remove(shmPath)
		return nil, fmt.Errorf("term: truncate shm %s: %w", shmPath, err)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(shmPath)
		return nil, fmt.Errorf("term: mmap shm %s: %w", shmPath, err)
	}
	if closeErr != nil {
		_ = syscall.Munmap(data)
		_ = os.Remove(shmPath)
		return nil, fmt.Errorf("term: close shm fd %s: %w", shmPath, closeErr)
	}
	return data, nil
}

func closeMappedFile(label, path string, data []byte) error {
	var errs []error
	if len(data) > 0 {
		if err := syscall.Munmap(data); err != nil {
			errs = append(errs, fmt.Errorf("term: munmap shm %s: %w", label, err))
		}
	}
	if err := removeIfExists(path); err != nil {
		errs = append(errs, fmt.Errorf("term: unlink shm %s: %w", label, err))
	}
	return errors.Join(errs...)
}

func removeIfExists(path string) error {
	if path == "" {
		return nil
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
