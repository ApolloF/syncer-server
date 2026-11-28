package protocol_test

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
)

// lit is a vector string: a JSON string, or {"repeat":s,"count":n}.
type lit string

func (l *lit) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*l = lit(s)
		return nil
	}
	var r struct {
		Repeat string `json:"repeat"`
		Count  int    `json:"count"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*l = lit(strings.Repeat(r.Repeat, r.Count))
	return nil
}

type vectorFile struct {
	Paths struct {
		Valid   []lit `json:"valid"`
		Invalid []struct {
			P   lit    `json:"p"`
			Why string `json:"why"`
		} `json:"invalid"`
	} `json:"paths"`
	GameIDs struct {
		Valid   []lit `json:"valid"`
		Invalid []struct {
			ID  lit    `json:"id"`
			Why string `json:"why"`
		} `json:"invalid"`
	} `json:"gameIds"`
	Fold struct {
		Equal     [][]string `json:"equal"`
		Different [][]string `json:"different"`
	} `json:"fold"`
	Tree []struct {
		Name  string `json:"name"`
		Files []struct {
			P string `json:"p"`
			S int64  `json:"s"`
			M int64  `json:"m"`
			H string `json:"h"`
		} `json:"files"`
		Tree string `json:"tree"`
	} `json:"tree"`
	Manifests []struct {
		Name     string          `json:"name"`
		OK       bool            `json:"ok"`
		Manifest json.RawMessage `json:"manifest"`
		Raw      *string         `json:"raw"`
		Error    string          `json:"error"`
		Files    int             `json:"files"`
	} `json:"manifests"`
	Errors struct {
		Codes  [][2]any `json:"codes"`
		Decode []struct {
			Name      string   `json:"name"`
			Status    int      `json:"status"`
			Body      string   `json:"body"`
			Code      string   `json:"code"`
			Message   string   `json:"message"`
			Missing   []string `json:"missing"`
			MinClient string   `json:"minClient"`
		} `json:"decode"`
	} `json:"errors"`
}

var (
	vectorsOnce sync.Once
	vectors     vectorFile
)

func loadVectors(t testing.TB) *vectorFile {
	t.Helper()
	vectorsOnce.Do(func() {
		data, err := os.ReadFile("testdata/vectors.json")
		if err == nil {
			err = json.Unmarshal(data, &vectors)
		}
		if err != nil {
			t.Fatalf("reading vectors: %v", err)
		}
	})
	if len(vectors.Paths.Valid) == 0 {
		t.Fatal("vectors.json is empty")
	}
	return &vectors
}
