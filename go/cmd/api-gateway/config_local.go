//go:build local
// +build local

package main

import "go.uber.org/zap"

var serviceName = "api-gateway"
var logLevel = zap.DebugLevel
var etcdEndpoints = "http://localhost:30005"
var local = true
var orchestratorURL = "http://localhost:8081/api/v1"
