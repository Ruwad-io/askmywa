// A version of askmywa that passes the checks made before an update and
// whose service then stops at once. Used by TestUpdateEndToEnd.
package main

import (
	"bufio"
	"fmt"
	"os"
)

var version string

// clean makes the service stop with exit code 0.
var clean string

func main() {
	switch os.Args[1] {
	case "version":
		fmt.Println("askmywa", version)
	case "serve":
		_, _ = bufio.NewReader(os.Stdin).ReadBytes('\n')
		fmt.Println(`{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"askmywa"}}}`)
	default:
		if clean == "" {
			os.Exit(1)
		}
	}
}
