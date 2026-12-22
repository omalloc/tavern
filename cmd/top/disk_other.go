//go:build !darwin && !linux

package main

func (s *diskSampler) device(string) string { return "" }
