//go:build !unix && !windows

package main

import (
	"errors"
	"os"
)

func lockInstanceFile(*os.File) (bool, error) {
	return false, errors.New("当前平台不支持单实例锁")
}
