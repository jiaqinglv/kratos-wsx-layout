package verify

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var _ Store = (*Manager)(nil)

func TestVerifyLimitsAndCapacity(t *testing.T) {
	now := time.Unix(1000, 0)
	m := New(Options{
		Length:    4,
		MaxLength: maxAllowedLength + 100,
		Now:       func() time.Time { return now },
	})
	if m.opts.MaxLength != maxAllowedLength {
		t.Fatalf("MaxLength = %d, want %d", m.opts.MaxLength, maxAllowedLength)
	}
	if _, err := randomDigits(maxAllowedLength + 1); !errors.Is(err, ErrLengthTooLarge) {
		t.Fatalf("randomDigits(too large) = %v, want ErrLengthTooLarge", err)
	}
	mSmall := New(Options{Length: 5, MaxLength: 2, Now: func() time.Time { return now }})
	if _, err := mSmall.Issue("u"); !errors.Is(err, ErrLengthTooLarge) {
		t.Fatalf("Issue(length too large) = %v, want ErrLengthTooLarge", err)
	}

	limited := New(Options{Length: 4, MaxSubjects: 1, Now: func() time.Time { return now }})
	code, err := limited.Issue("a")
	if err != nil {
		t.Fatalf("Issue(a) error = %v", err)
	}
	if _, err := limited.Issue("b"); !errors.Is(err, ErrTooManySubjects) {
		t.Fatalf("Issue(b) error = %v, want ErrTooManySubjects", err)
	}
	// Existing subject may be overwritten even when capacity is full.
	code, err = limited.Issue("a")
	if err != nil {
		t.Fatalf("Issue(a overwrite) error = %v", err)
	}
	if err := limited.Verify("a", code); err != nil {
		t.Fatalf("Verify(a) error = %v", err)
	}
	if _, err := limited.Issue("b"); err != nil {
		t.Fatalf("Issue(b after release) error = %v", err)
	}
}

func TestVerifyExpiredCooldownWithoutPeriodicCleanup(t *testing.T) {
	now := time.Unix(1000, 0)
	m := New(Options{
		Length:   4,
		TTL:      time.Hour,
		Cooldown: 10 * time.Second,
		Now:      func() time.Time { return now },
	})
	if _, err := m.Issue("a"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.nextCleanup = now.Add(time.Hour)
	m.mu.Unlock()
	now = now.Add(20 * time.Second)
	code, err := m.Issue("a")
	if err != nil {
		t.Fatalf("Issue(a after cooldown) error = %v", err)
	}
	if err := m.Verify("a", code); err != nil {
		t.Fatalf("Verify(a) error = %v", err)
	}
}

func TestVerifyExpiredEntryWithoutPeriodicCleanup(t *testing.T) {
	now := time.Unix(1000, 0)
	m := New(Options{
		Length: 4,
		TTL:    time.Minute,
		Now:    func() time.Time { return now },
	})
	if _, err := m.Issue("x"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.nextCleanup = now.Add(time.Hour)
	m.mu.Unlock()
	now = now.Add(2 * time.Minute)
	if err := m.Verify("x", "0000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Verify(expired) = %v, want ErrNotFound", err)
	}
	m.mu.Lock()
	_, exists := m.data["x"]
	m.mu.Unlock()
	if exists {
		t.Fatal("expired entry not removed")
	}
}

func TestIssueRechecksStateAfterRandomGeneration(t *testing.T) {
	now := time.Unix(1000, 0)
	m := New(Options{
		Length:   2,
		Cooldown: time.Minute,
		Now:      func() time.Time { return now },
	})
	orig := digitsGenerator
	defer func() { digitsGenerator = orig }()
	var once sync.Once
	digitsGenerator = func(length int) (string, error) {
		once.Do(func() {
			m.mu.Lock()
			m.cooldowns["u"] = now.Add(time.Minute)
			m.mu.Unlock()
		})
		return orig(length)
	}
	if _, err := m.Issue("u"); !errors.Is(err, ErrCooldown) {
		t.Fatalf("Issue() error = %v, want ErrCooldown", err)
	}
}

func TestIssueRandomGenerationOutsideLock(t *testing.T) {
	m := New(Options{Length: 1})
	orig := digitsGenerator
	defer func() { digitsGenerator = orig }()
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	first := true
	digitsGenerator = func(length int) (string, error) {
		mu.Lock()
		block := first
		if first {
			first = false
		}
		mu.Unlock()
		if block {
			close(started)
			<-release
		}
		return orig(length)
	}
	errCh := make(chan error, 2)
	go func() {
		_, err := m.Issue("a")
		errCh <- err
	}()
	<-started
	go func() {
		_, err := m.Issue("b")
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Issue(b) error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Issue blocked while random generation was in progress")
	}
	close(release)
	if err := <-errCh; err != nil {
		t.Fatalf("Issue(a) error = %v", err)
	}
}

func TestIssueConcurrentCooldownAndCapacity(t *testing.T) {
	t.Run("same subject cooldown", func(t *testing.T) {
		m := New(Options{Length: 4, Cooldown: time.Minute})
		const workers = 32
		var success atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		errCh := make(chan error, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := m.Issue("same")
				if err == nil {
					success.Add(1)
				} else {
					errCh <- err
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)
		if success.Load() != 1 {
			t.Fatalf("successes = %d, want 1", success.Load())
		}
		for err := range errCh {
			if !errors.Is(err, ErrCooldown) {
				t.Fatalf("unexpected error = %v, want ErrCooldown", err)
			}
		}
	})

	t.Run("subject capacity", func(t *testing.T) {
		const (
			maxSubjects = 5
			workers     = 32
		)
		m := New(Options{Length: 4, MaxSubjects: maxSubjects})
		var success atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		errCh := make(chan error, workers)
		for i := range workers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				subject := "user-" + string(rune('a'+i))
				_, err := m.Issue(subject)
				if err == nil {
					success.Add(1)
				} else {
					errCh <- err
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(errCh)
		if success.Load() != maxSubjects {
			t.Fatalf("successes = %d, want %d", success.Load(), maxSubjects)
		}
		for err := range errCh {
			if !errors.Is(err, ErrTooManySubjects) {
				t.Fatalf("unexpected error = %v, want ErrTooManySubjects", err)
			}
		}
	})
}

func TestVerifySubjectCapacityCountsUniqueSubjects(t *testing.T) {
	now := time.Unix(1000, 0)
	m := New(Options{
		Length:      4,
		Cooldown:    time.Minute,
		MaxSubjects: 2,
		Now:         func() time.Time { return now },
	})
	// "a" 同时存在于 data 与 cooldowns，只应占用一个名额。
	if _, err := m.Issue("a"); err != nil {
		t.Fatalf("Issue(a) error = %v", err)
	}
	codeB, err := m.Issue("b")
	if err != nil {
		t.Fatalf("Issue(b) error = %v, want allowed with unique capacity", err)
	}
	if _, err := m.Issue("c"); !errors.Is(err, ErrTooManySubjects) {
		t.Fatalf("Issue(c) error = %v, want ErrTooManySubjects", err)
	}
	// 校验后 data 删除但 cooldown 保留，唯一 subject 数仍为 2。
	if err := m.Verify("b", codeB); err != nil {
		t.Fatalf("Verify(b) error = %v", err)
	}
	if _, err := m.Issue("c"); !errors.Is(err, ErrTooManySubjects) {
		t.Fatalf("Issue(c after verify) error = %v, want ErrTooManySubjects", err)
	}
	now = now.Add(time.Minute)
	if _, err := m.Issue("c"); err != nil {
		t.Fatalf("Issue(c after cooldown) error = %v", err)
	}
}

func TestVerifySamplesTimeInsideLock(t *testing.T) {
	var nowMu sync.Mutex
	now := time.Unix(1000, 0)
	m := New(Options{
		Length:      4,
		TTL:         time.Minute,
		MaxAttempts: 1,
		Now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	})
	code, err := m.Issue("u")
	if err != nil {
		t.Fatal(err)
	}
	// 持有锁期间推进时钟：Verify 必须在拿到锁后读取时间，看到已过期。
	m.mu.Lock()
	nowMu.Lock()
	now = now.Add(2 * time.Minute)
	nowMu.Unlock()
	verified := make(chan error, 1)
	go func() { verified <- m.Verify("u", code) }()
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-verified:
		t.Fatalf("Verify completed before lock released: %v", err)
	default:
	}
	m.mu.Unlock()
	if err := <-verified; !errors.Is(err, ErrNotFound) {
		t.Fatalf("Verify(expired after lock) error = %v, want ErrNotFound", err)
	}

	// Issue 第二次加锁后重新取时间：随机数生成期间时钟推进应写入新的过期时间。
	nowMu.Lock()
	now = time.Unix(2000, 0)
	nowMu.Unlock()
	orig := digitsGenerator
	defer func() { digitsGenerator = orig }()
	blocked := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	digitsGenerator = func(length int) (string, error) {
		once.Do(func() {
			close(blocked)
			<-release
		})
		return orig(length)
	}
	issued := make(chan error, 1)
	go func() {
		_, err := m.Issue("v")
		issued <- err
	}()
	<-blocked
	m.mu.Lock()
	nowMu.Lock()
	now = time.Unix(2000, 0).Add(30 * time.Second)
	nowMu.Unlock()
	m.mu.Unlock()
	close(release)
	if err := <-issued; err != nil {
		t.Fatalf("Issue(v) error = %v", err)
	}
	m.mu.Lock()
	entry := m.data["v"]
	expires := entry.expiresAt
	m.mu.Unlock()
	if want := time.Unix(2000, 0).Add(30*time.Second + time.Minute); !expires.Equal(want) {
		t.Fatalf("expiresAt = %s, want %s", expires, want)
	}
}

func TestVerifyCapacityIgnoresExpiredEntriesWithoutCleanup(t *testing.T) {
	t.Run("expired data and cooldown at exact boundary", func(t *testing.T) {
		now := time.Unix(1000, 0)
		m := New(Options{
			Length:      4,
			TTL:         10 * time.Second,
			Cooldown:    10 * time.Second,
			MaxSubjects: 1,
			Now:         func() time.Time { return now },
		})
		if _, err := m.Issue("a"); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		m.nextCleanup = now.Add(time.Hour)
		m.mu.Unlock()
		// 恰好到达 expiresAt/cooldown 截止时间，按契约已经过期。
		now = now.Add(10 * time.Second)
		if _, err := m.Issue("b"); err != nil {
			t.Fatalf("Issue(b at expiry boundary) error = %v, want allowed", err)
		}
		if _, err := m.Issue("c"); !errors.Is(err, ErrTooManySubjects) {
			t.Fatalf("Issue(c while b active) error = %v, want ErrTooManySubjects", err)
		}
		now = now.Add(10 * time.Second)
		if _, err := m.Issue("c"); err != nil {
			t.Fatalf("Issue(c after b expired) error = %v, want allowed", err)
		}
	})

	t.Run("expired data with active cooldown still counts", func(t *testing.T) {
		now := time.Unix(1000, 0)
		m := New(Options{
			Length:      4,
			TTL:         5 * time.Second,
			Cooldown:    20 * time.Second,
			MaxSubjects: 1,
			Now:         func() time.Time { return now },
		})
		if _, err := m.Issue("a"); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		m.nextCleanup = now.Add(time.Hour)
		m.mu.Unlock()
		// 验证码已过期但冷却仍有效，subject 仍占用唯一容量名额。
		now = now.Add(10 * time.Second)
		if _, err := m.Issue("b"); !errors.Is(err, ErrTooManySubjects) {
			t.Fatalf("Issue(b) error = %v, want ErrTooManySubjects", err)
		}
		now = now.Add(10 * time.Second)
		if _, err := m.Issue("b"); err != nil {
			t.Fatalf("Issue(b after cooldown boundary) error = %v, want allowed", err)
		}
	})
}

func TestVerifyExpiredExistingSubjectCannotBypassCapacity(t *testing.T) {
	now := time.Unix(1000, 0)
	m := New(Options{
		Length:      4,
		TTL:         10 * time.Second,
		MaxSubjects: 1,
		Now:         func() time.Time { return now },
	})
	if _, err := m.Issue("a"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.nextCleanup = now.Add(time.Hour)
	m.mu.Unlock()
	// a 过期后不再占用名额，b 可写入；a 的过期条目仍留在 data 中。
	now = now.Add(10 * time.Second)
	if _, err := m.Issue("b"); err != nil {
		t.Fatalf("Issue(b) error = %v, want allowed", err)
	}
	if _, err := m.Issue("a"); !errors.Is(err, ErrTooManySubjects) {
		t.Fatalf("Issue(a expired entry overwrite) error = %v, want ErrTooManySubjects", err)
	}
	// b 过期后容量释放，a 可重新签发。
	now = now.Add(10 * time.Second)
	code, err := m.Issue("a")
	if err != nil {
		t.Fatalf("Issue(a after b expired) error = %v, want allowed", err)
	}
	if err := m.Verify("a", code); err != nil {
		t.Fatalf("Verify(a) error = %v", err)
	}
}

func TestVerifySubjectValidation(t *testing.T) {
	now := time.Unix(1000, 0)
	defaults := New(Options{Now: func() time.Time { return now }})
	if defaults.opts.MaxSubjectLength != defaultMaxSubjectLength {
		t.Fatalf("MaxSubjectLength = %d, want %d", defaults.opts.MaxSubjectLength, defaultMaxSubjectLength)
	}
	clamped := New(Options{
		MaxSubjectLength: maxAllowedSubjectLength + 1,
		Now:              func() time.Time { return now },
	})
	if clamped.opts.MaxSubjectLength != maxAllowedSubjectLength {
		t.Fatalf("MaxSubjectLength = %d, want %d", clamped.opts.MaxSubjectLength, maxAllowedSubjectLength)
	}

	m := New(Options{Length: 4, MaxSubjectLength: 4, Now: func() time.Time { return now }})
	for _, subject := range []string{"", " ", "\t\n", "   "} {
		if _, err := m.Issue(subject); !errors.Is(err, ErrSubjectEmpty) {
			t.Fatalf("Issue(%q) error = %v, want ErrSubjectEmpty", subject, err)
		}
		if err := m.Verify(subject, "1234"); !errors.Is(err, ErrSubjectEmpty) {
			t.Fatalf("Verify(%q) error = %v, want ErrSubjectEmpty", subject, err)
		}
	}
	tooLong := strings.Repeat("a", 5)
	if _, err := m.Issue(tooLong); !errors.Is(err, ErrSubjectTooLong) {
		t.Fatalf("Issue(too long) error = %v, want ErrSubjectTooLong", err)
	}
	if err := m.Verify(tooLong, "1234"); !errors.Is(err, ErrSubjectTooLong) {
		t.Fatalf("Verify(too long) error = %v, want ErrSubjectTooLong", err)
	}
	code, err := m.Issue("abcd")
	if err != nil {
		t.Fatalf("Issue(max length) error = %v", err)
	}
	if err := m.Verify("abcd", code); err != nil {
		t.Fatalf("Verify(max length) error = %v", err)
	}
}
