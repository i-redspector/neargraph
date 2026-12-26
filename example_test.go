package neargraph_test

import (
	"fmt"
	"log"
	"os"

	"github.com/i-redspector/neargraph"
)

func Example() {
	dir, err := os.MkdirTemp("", "")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)

	db, err := neargraph.Open(dir, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	fruit, err := db.Create("fruit", neargraph.Config{
		Dim:    3,
		Fields: map[string]neargraph.FieldType{"grams": neargraph.Number},
	})
	if err != nil {
		log.Fatal(err)
	}
	err = fruit.Upsert(
		neargraph.Point{ID: "apple", Vector: []float32{0.9, 0.1, 0.3}, Data: []byte(`{"grams": 180}`)},
		neargraph.Point{ID: "cherry", Vector: []float32{0.8, 0.0, 0.9}, Data: []byte(`{"grams": 8}`)},
		neargraph.Point{ID: "banana", Vector: []float32{0.1, 0.9, 0.2}, Data: []byte(`{"grams": 120}`)},
	)
	if err != nil {
		log.Fatal(err)
	}

	light := 150.0
	hits, err := fruit.Search(neargraph.Query{
		Vector: []float32{1, 0, 0.4},
		K:      2,
		Filter: neargraph.Filter{"grams": {Lt: &light}},
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, h := range hits {
		fmt.Printf("%s %.2f %s\n", h.ID, h.Distance, h.Data)
	}
	// Output:
	// cherry 0.11 {"grams": 8}
	// banana 0.82 {"grams": 120}
}
