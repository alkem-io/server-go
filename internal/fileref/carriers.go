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
	var carriers []Carrier
	for _, line := range strings.Split(strings.TrimSpace(storageCarriers), "\n") {
		table, names, _ := strings.Cut(line, "\t")
		carriers = append(carriers, Carrier{Table: table, Columns: strings.Split(names, ",")})
	}
	return carriers
}
