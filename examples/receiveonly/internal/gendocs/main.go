// Command gendocs writes the setup page for the receive-only scaffold.
package main

import (
	"bytes"
	"log"
	"os"

	"github.com/getsphericon/integrations/callbackkit"
	"github.com/getsphericon/integrations/examples/receiveonly"
)

func main() {
	var page bytes.Buffer
	if err := callbackkit.WriteDocs(&page, receiveonly.New().Manifest()); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("SETUP.md", page.Bytes(), 0o644); err != nil {
		log.Fatal(err)
	}
}
