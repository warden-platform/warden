package main

import (
	"context"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gitee.com/warden-platform/warden/server/internal/mcp"
)

const version = "0.2.0"

func main() {
	logger := log.New(os.Stderr, "warden-mcp: ", 0)

	endpoint := strings.TrimSpace(os.Getenv("WARDEN_API_ENDPOINT"))
	apiKey := strings.TrimSpace(os.Getenv("WARDEN_AGENT_API_KEY"))
	if endpoint == "" || apiKey == "" {
		logger.Fatal("WARDEN_API_ENDPOINT 和 WARDEN_AGENT_API_KEY 必须配置")
	}

	requestTimeout := durationFromEnv("WARDEN_MCP_TIMEOUT_SECONDS", 30)
	client, err := mcp.NewClient(endpoint, apiKey, requestTimeout)
	if err != nil {
		logger.Fatal(err)
	}

	maxWait := durationFromEnv("WARDEN_MCP_MAX_WAIT_SECONDS", 60)
	allowWrites := boolFromEnv("WARDEN_MCP_ALLOW_WRITES", false)

	webURL := strings.TrimSpace(os.Getenv("WARDEN_WEB_URL"))
	if webURL == "" {
		webURL = webURLFromEndpoint(endpoint)
	}

	startupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	identity, err := client.Me(startupCtx)
	cancel()
	if err != nil {
		logger.Fatalf("Warden 认证失败: %v", err)
	}

	tools := mcp.Tools(client, identity.Capabilities, maxWait, allowWrites, webURL)
	if len(tools) == 0 {
		logger.Println("当前 API Key 没有资源或执行读取 Scope，MCP 工具列表为空")
	}

	instructions := mcp.ReadOnlyInstructions
	if allowWrites {
		instructions = mcp.WriteInstructions
	}

	server := mcp.NewServer("warden-mcp", version, instructions, tools, os.Stdin, os.Stdout, logger)
	if err := server.Run(context.Background()); err != nil {
		logger.Fatalf("运行失败: %v", err)
	}
}

func durationFromEnv(name string, fallbackSeconds int) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return time.Duration(fallbackSeconds) * time.Second
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return time.Duration(fallbackSeconds) * time.Second
	}
	return time.Duration(value) * time.Second
}

func boolFromEnv(name string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	switch raw {
	case "":
		return fallback
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func webURLFromEndpoint(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}
