package fileref

import (
	_ "embed"
	"strings"
)

//go:embed carriers.tsv
var storageCarriers string

type Carrier struct {
	Table   string
	Columns []string
}

// StorageCarriers is the list shared by the repair command and the writer gate.
func StorageCarriers() []Carrier {
	lines := strings.Split(strings.TrimSpace(storageCarriers), "\n")
	carriers := make([]Carrier, 0, len(lines))
	for _, line := range lines {
		table, names, _ := strings.Cut(line, "\t")
		carriers = append(carriers, Carrier{Table: table, Columns: strings.Split(names, ",")})
	}
	return carriers
}
