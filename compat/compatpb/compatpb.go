// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

// Package compatpb is the test service of the ranger/Connect compatibility
// matrix. One proto file produces the protobuf types, the ranger client and
// server (compat.ranger.go) and the Connect v2 client and handler
// (compatpbconnect).
package compatpb

//go:generate protoc --go_out=. --go_opt=paths=source_relative --rangerrpc_out=. --connect-go_out=. --connect-go_opt=paths=source_relative compat.proto
