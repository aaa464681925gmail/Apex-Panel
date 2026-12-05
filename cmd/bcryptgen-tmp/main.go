package main

import (
	"fmt"
	"x-ui/util/crypto"
)

func main() {
	h, err := crypto.HashPasswordAsBcrypt("Test61Verify!")
	if err != nil {
		panic(err)
	}
	fmt.Println(h)
}
