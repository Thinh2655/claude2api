package router

import (
	"claude2api/config"
	"claude2api/core"
	"claude2api/middleware"
	"claude2api/service"
	"net/http"

	"github.com/gin-gonic/gin"
)

func SetupRoutes(r *gin.Engine) {
	// Artifact origins must never serve the authenticated UI or key-management APIs.
	var gateway http.Handler
	if config.ConfigInstance.EnableGateway {
		gateway = core.NewGatewayHandler()
		r.Use(func(c *gin.Context) {
			if core.IsGatewayArtifactHost(c.Request.Host) {
				gateway.ServeHTTP(c.Writer, c.Request)
				c.Abort()
				return
			}
			c.Next()
		})
	}
	// Apply middleware
	r.Use(middleware.CORSMiddleware())

	// Health check endpoint
	r.GET("/health", service.HealthCheckHandler)

	// Key management UI + API
	r.GET("/keys", service.KeysPageHandler)
	authedKeys := r.Group("/keys/api", middleware.AuthMiddleware())
	{
		authedKeys.GET("/backup", service.BackupExportHandler)
		authedKeys.POST("/backup", service.BackupImportHandler)
		authedKeys.GET("", service.KeysListHandler)
		authedKeys.POST("/add", service.KeyAddHandler)
		authedKeys.POST("/delete", service.KeyDeleteHandler)
		authedKeys.POST("/toggle", service.KeyToggleHandler)
		authedKeys.POST("/unlock", service.KeyUnlockHandler)
		authedKeys.GET("/gateway", service.GatewayKeyGetHandler)
		authedKeys.POST("/gateway", service.GatewayKeySetHandler)
		authedKeys.GET("/tools", service.ToolsGetHandler)
		authedKeys.POST("/tools", service.ToolsSetHandler)
		authedKeys.GET("/mcp", service.MCPGetHandler)
		authedKeys.POST("/mcp", service.MCPSetHandler)
		authedKeys.POST("/mcp/sync", service.MCPSyncHandler)
		authedKeys.POST("/mcp/delete", service.MCPDeleteHandler)
		authedKeys.GET("/mcp/tools", service.MCPToolsHandler)
		authedKeys.POST("/mcp/permissions", service.MCPPermissionsHandler)
		authedKeys.GET("/privacy", service.PrivacyGetHandler)
		authedKeys.POST("/privacy/sync", service.PrivacySyncHandler)
		authedKeys.GET("/memory", service.MemoryGetHandler)
		authedKeys.POST("/memory/sync", service.MemorySyncHandler)
		authedKeys.GET("/temporary-chat", service.TemporaryChatHandler)
		authedKeys.POST("/temporary-chat", service.TemporaryChatHandler)
		authedKeys.GET("/chat-delete", service.ChatDeleteHandler)
		authedKeys.POST("/chat-delete", service.ChatDeleteHandler)
		authedKeys.GET("/last-image", service.LastImageGetHandler)
		authedKeys.POST("/last-image", service.LastImageSetHandler)
		authedKeys.POST("/check", service.KeyCheckHandler)
		authedKeys.GET("/recent", service.RecentRequestsHandler)
		authedKeys.GET("/recent/stream", service.RecentStreamHandler)
	}

	// API routes use auth middleware per-group so the gateway can stay open
	authed := r.Group("/", middleware.AuthMiddleware())
	{
		// Chat completions endpoint (OpenAI-compatible)
		authed.POST("/v1/chat/completions", service.ChatCompletionsHandler)
		authed.GET("/v1/models", service.MoudlesHandler)

		if config.ConfigInstance.EnableMirrorApi {
			authed.POST(config.ConfigInstance.MirrorApiPrefix+"/v1/chat/completions", service.MirrorChatHandler)
			authed.GET(config.ConfigInstance.MirrorApiPrefix+"/v1/models", service.MoudlesHandler)
		}

		// HuggingFace compatible routes
		authed.POST("/hf/v1/chat/completions", service.ChatCompletionsHandler)
		authed.GET("/hf/v1/models", service.MoudlesHandler)
	}

	// Gateway: serve the real claude.ai web UI on localhost. Mounted as a
	// no-route fallback AFTER the API routes, like rust-chat2api does.
	if config.ConfigInstance.EnableGateway {
		r.NoRoute(func(c *gin.Context) {
			gateway.ServeHTTP(c.Writer, c.Request)
		})
	} else {
		r.NoRoute(middleware.AuthMiddleware(), func(c *gin.Context) {
			c.JSON(404, gin.H{"error": "Not found"})
		})
	}
}
