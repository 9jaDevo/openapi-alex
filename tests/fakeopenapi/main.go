// fakeopenapi serves the fake Openapi of the tests, to try Alex by hand
// without an account: make demo.
package main

import (
	"fmt"
	"net/http"
	"os"

	"github.com/openapi/openapi-alex/internal/fakeapi"
)

func main() {
	addr := "127.0.0.1:18200"
	if len(os.Args) > 1 {
		addr = os.Args[1]
	}
	s := fakeapi.New()
	s.Included = 3
	fmt.Fprintln(os.Stderr, "fake Openapi on http://"+addr)
	if err := http.ListenAndServe(addr, s); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
