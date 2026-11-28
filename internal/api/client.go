package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/ApolloF/syncer-server/protocol"
)

// version is a Syncer release: major.minor.patch with an optional
// pre-release ("1.2.0-rc.1"), which sorts before the release.
type version struct {
	parts [3]int
	pre   string
}

func parseVersion(s string) (version, bool) {
	var v version
	s = strings.TrimPrefix(s, "v")
	s, _, _ = strings.Cut(s, "+")
	s, v.pre, _ = strings.Cut(s, "-")
	nums := strings.Split(s, ".")
	if len(nums) != 3 {
		return v, false
	}
	for i, n := range nums {
		x, err := strconv.Atoi(n)
		if err != nil || x < 0 || n == "" {
			return v, false
		}
		v.parts[i] = x
	}
	return v, true
}

func (v version) less(w version) bool {
	for i := range v.parts {
		if v.parts[i] != w.parts[i] {
			return v.parts[i] < w.parts[i]
		}
	}
	return v.pre != "" && w.pre == ""
}

func (v version) String() string {
	s := strconv.Itoa(v.parts[0]) + "." + strconv.Itoa(v.parts[1]) + "." + strconv.Itoa(v.parts[2])
	if v.pre != "" {
		s += "-" + v.pre
	}
	return s
}

// syncerVersion reads the version from a "Syncer/<version>" User-Agent.
func syncerVersion(ua string) (version, bool) {
	rest, ok := strings.CutPrefix(ua, "Syncer/")
	if !ok {
		return version{}, false
	}
	rest, _, _ = strings.Cut(rest, " ")
	return parseVersion(rest)
}

// clientCheck answers client_too_old, with minClient, to a Syncer older
// than the API serves. Other clients, and Syncer builds without a release
// version (development builds), are let through.
func (a *API) clientCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v, ok := syncerVersion(r.UserAgent()); ok && v.less(a.minClient) {
			e := protocol.NewError(protocol.CodeClientTooOld, "this Syncer is too old for the server: update Syncer")
			e.MinClient = a.minClient.String()
			writeProtocolError(w, e)
			return
		}
		next.ServeHTTP(w, r)
	})
}
