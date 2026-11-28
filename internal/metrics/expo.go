package metrics

import (
	"io"
	"strconv"
	"strings"
)

type label struct{ name, value string }

type sample struct {
	labels []label
	value  int64
}

// family is one metric: its name, help, type and samples.
type family struct {
	name, help, typ string
	samples         []sample
}

func less(a, b sample) bool {
	for i := range a.labels {
		if a.labels[i].value != b.labels[i].value {
			return a.labels[i].value < b.labels[i].value
		}
	}
	return false
}

var escaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// write prints families in the text exposition format. Label values are
// escaped: user and PC names come from people.
func write(w io.Writer, fams []family) error {
	var b strings.Builder
	for _, f := range fams {
		b.WriteString("# HELP " + f.name + " " + strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(f.help) + "\n")
		b.WriteString("# TYPE " + f.name + " " + f.typ + "\n")
		for _, s := range f.samples {
			b.WriteString(f.name)
			if len(s.labels) > 0 {
				b.WriteByte('{')
				for i, l := range s.labels {
					if i > 0 {
						b.WriteByte(',')
					}
					b.WriteString(l.name + `="` + escaper.Replace(l.value) + `"`)
				}
				b.WriteByte('}')
			}
			b.WriteString(" " + strconv.FormatInt(s.value, 10) + "\n")
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
