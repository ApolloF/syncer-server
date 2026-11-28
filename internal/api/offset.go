package api

// parseOffset reads an Upload-Offset header: a decimal number of at most 18
// digits, without sign, spaces or leading zeros. strconv.ParseInt would
// also take "+5" and "-0"; the protocol has one spelling per offset.
func parseOffset(s string) (int64, bool) {
	if s == "" || len(s) > 18 || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	var n int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, true
}
