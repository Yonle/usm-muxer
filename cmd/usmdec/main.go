package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/Yonle/usm-muxer/internal/usm"
)

func main() {
	var (
		inputPath  = flag.String("i", "", "input encrypted USM path")
		outputPath = flag.String("o", "decrypted.usm", "output decrypted USM path")
		key        = flag.Uint64("key", 0, "shared USM encryption key (decimal or 0x-prefixed hexadecimal)")
	)
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s -i encrypted.usm -key KEY [-o decrypted.usm]\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	keyProvided := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "key" {
			keyProvided = true
		}
	})
	if *inputPath == "" || !keyProvided || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}

	if *key&0xFF00000000000000 != 0 {
		log.Printf("warning: only the lower 56 bits of the encryption key are used")
	}

	if err := usm.DecryptFile(*inputPath, *outputPath, *key); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("decrypted %s -> %s\n", *inputPath, *outputPath)
}
