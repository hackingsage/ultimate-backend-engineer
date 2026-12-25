package main

import "errors"

var errLocked = errors.New("another node is using this folder")
