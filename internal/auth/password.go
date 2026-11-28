package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// argon2id parameters from docs/design.md: 64 MiB, 3 passes. At most
// maxHashes run at once, so a burst of logins cannot exhaust memory, and at
// most maxHashWaiting tries wait for one, so a flood of them cannot pile up
// requests that are never cut off.
const (
	argonMemory    = 64 * 1024 // KiB
	argonPasses    = 3
	argonThreads   = 4
	argonKeyLen    = 32
	argonSaltLen   = 16
	maxHashes      = 2
	maxHashWaiting = 32

	minPassword = 10   // runes
	maxPassword = 1024 // bytes
	maxName     = 64   // runes, user and PC names
	// maxNameBytes is the longest name that can pass validName.
	maxNameBytes = maxName * utf8.UTFMax
)

// hasher turns passwords into stored hashes and checks them. Tests swap in
// one that counts calls.
type hasher interface {
	hash(password string) (string, error)
	verify(password, encoded string) bool
}

type argon2id struct{}

func (argon2id) hash(password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	_, _ = rand.Read(salt)
	key := argon2.IDKey([]byte(password), salt, argonPasses, argonMemory, argonThreads, argonKeyLen)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonPasses, argonThreads, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// verify checks password against a PHC string. The parameters are read
// from it but bounded, so a damaged row cannot make one check take minutes.
func (argon2id) verify(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return false
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	if m < 8*1024 || m > 256*1024 || t < 1 || t > 10 || p < 1 || p > 16 {
		return false
	}
	b64 := base64.RawStdEncoding
	salt, err := b64.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return false
	}
	want, err := b64.DecodeString(parts[5])
	if err != nil || len(want) < 16 || len(want) > 64 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// slot waits for one of the maxHashes hashing slots. With maxHashWaiting
// tries already waiting it answers ErrRateLimited at once.
func (s *Service) slot(ctx context.Context) (release func(), err error) {
	if s.hashWaiting.Add(1) > maxHashWaiting {
		s.hashWaiting.Add(-1)
		return nil, ErrRateLimited
	}
	defer s.hashWaiting.Add(-1)
	select {
	case s.hashSlots <- struct{}{}:
		return func() { <-s.hashSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) hashPassword(ctx context.Context, password string) (string, error) {
	release, err := s.slot(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return s.pw.hash(password)
}

// checkPassword verifies password against encoded. An empty encoded (no
// such user, or one without a password) is checked against a dummy hash, so
// the answer takes as long as for a real user and is always false.
func (s *Service) checkPassword(ctx context.Context, password, encoded string) (bool, error) {
	known := encoded != ""
	if !known {
		var err error
		s.dummyOnce.Do(func() { s.dummy, err = s.pw.hash(newSecret(16)) })
		if err != nil {
			return false, err
		}
		encoded = s.dummy
	}
	release, err := s.slot(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	ok := s.pw.verify(password, encoded)
	return ok && known, nil
}

func validPassword(pw string) error {
	if utf8.RuneCountInString(pw) < minPassword {
		return fmt.Errorf("%w: the password needs at least %d characters", ErrInvalid, minPassword)
	}
	if len(pw) > maxPassword || !utf8.ValidString(pw) {
		return fmt.Errorf("%w: the password is too long", ErrInvalid)
	}
	return nil
}

// validName checks a user or PC name: 1 to 64 characters of valid UTF-8,
// no control characters, no space at either end.
func validName(kind, name string) error {
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxName || strings.TrimSpace(name) != name {
		return fmt.Errorf("%w: a %s name is 1 to %d characters without spaces at the ends", ErrInvalid, kind, maxName)
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return fmt.Errorf("%w: the %s name has a control character", ErrInvalid, kind)
		}
	}
	return nil
}
