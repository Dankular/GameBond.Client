//go:build !windows

package main

import "context"

func holdPromiscuous(context.Context, func() string, func(map[string]any)) {}
