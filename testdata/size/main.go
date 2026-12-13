// A minimal reader for comparing linked binary sizes across revisions.
package main

import (
	"context"

	"github.com/open-ships/n2k"
)

func main() {
	var count int
	for message, err := range n2k.Receive(context.Background(), n2k.File("testdata/sample.log")) {
		if err != nil {
			panic(err)
		}
		if message.PGNNumber() != 0 {
			count++
		}
	}
	println(count)
}
