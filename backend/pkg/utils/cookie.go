package utils

import (
	"net/http"
	"os"

	"github.com/gin-gonic/gin"
)

func SetAuthCookie(c *gin.Context, token string) {
	isSecure := os.Getenv("ENV") == "production" // true if production
	domain := os.Getenv("COOKIE_DOMAIN")
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie("accessToken", token, 3600*24, "/", domain, isSecure, true)
}

func ClearAuthCookie(c *gin.Context) {
	isSecure := os.Getenv("ENV") == "production"
	domain := os.Getenv("COOKIE_DOMAIN")
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie("accessToken", "", -1, "/", domain, isSecure, true)
}
