package api

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/gin-gonic/gin"

	"github.com/srl-labs/clab-api-server/internal/clab"
	"github.com/srl-labs/clab-api-server/internal/models"
)

var probeCodeRegex = regexp.MustCompile(`^[0-9a-fA-F]{16}$`)

// @Summary Probe from the network of a lab node
// @Description Runs a command in a clean container (server setting PROBE_IMAGE) that shares the network of a lab node, and optionally reports whether another node of the lab itself answered the ping that carries a code (an echo reply leaving eth1 or up that did not come in first), and which TCP connections and traceroute packets the nodes in watch opened and answered themselves. Without a command it only listens, until the code is heard or the time is over. Takes no lab lifecycle lock.
// @Tags Labs
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param labName path string true "Name of the lab"
// @Param probe_request body models.ProbeRequest true "Probe to run"
// @Success 200 {object} models.ProbeResponse "Command result, also when it exits non-zero"
// @Failure 400 {object} models.ErrorResponse "Invalid input"
// @Failure 401 {object} models.ErrorResponse "Unauthorized"
// @Failure 404 {object} models.ErrorResponse "Lab not found"
// @Failure 409 {object} models.ErrorResponse "Node is not a running container of the lab"
// @Failure 500 {object} models.ErrorResponse "Internal server error"
// @Failure 501 {object} models.ErrorResponse "PROBE_IMAGE is not set or missing"
// @Failure 504 {object} models.ErrorResponse "Command did not finish in timeoutSeconds"
// @Router /api/v1/labs/{labName}/probe [post]
func ProbeHandler(c *gin.Context) {
	username := c.GetString("username")
	labName := c.Param("labName")
	if !isValidLabName(labName) {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{Error: "Invalid characters in lab name."})
		return
	}
	var req models.ProbeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{Error: "Invalid request body: " + err.Error()})
		return
	}
	if !isValidContainerName(req.Node) || (req.Listen != nil && !isValidContainerName(req.Listen.Node)) {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{Error: "Invalid characters in node name."})
		return
	}
	if strings.TrimSpace(req.Command) == "" && (req.Command != "" || req.Listen == nil || len(req.Watch) > 0) {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{Error: "Command cannot be empty, except to only listen."})
		return
	}
	if len(req.Watch) > 3 || slices.ContainsFunc(req.Watch, func(node string) bool { return !isValidContainerName(node) }) {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{Error: "watch must be at most 3 node names."})
		return
	}
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = 60
	}
	if req.TimeoutSeconds < 1 || req.TimeoutSeconds > 120 {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{Error: "timeoutSeconds must be 1 to 120."})
		return
	}
	opts := clab.ProbeOptions{
		LabName: labName,
		Node:    req.Node,
		Command: req.Command,
		Timeout: time.Duration(req.TimeoutSeconds) * time.Second,
		Watch:   req.Watch,
	}
	if req.Listen != nil {
		if !probeCodeRegex.MatchString(req.Listen.CodeHex) {
			c.JSON(http.StatusBadRequest, models.ErrorResponse{Error: "listen.codeHex must be 16 hex characters."})
			return
		}
		opts.ListenNode, opts.CodeHex = req.Listen.Node, req.Listen.CodeHex
	}

	if _, err := verifyLabOwnership(c, username, labName); err != nil {
		return
	}
	svc := GetClabService()
	if svc == nil {
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{Error: "Containerlab service not initialized"})
		return
	}

	// The command and the code stay out of the log.
	result, err := svc.Probe(c.Request.Context(), opts)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, clab.ErrProbeUnavailable):
			status = http.StatusNotImplemented
		case errors.Is(err, clab.ErrProbeNode):
			status = http.StatusConflict
		case errors.Is(err, clab.ErrProbeTimeout):
			status = http.StatusGatewayTimeout
		}
		log.Warnf("Probe user '%s' lab '%s' node '%s' failed: %v", username, labName, req.Node, err)
		c.JSON(status, models.ErrorResponse{Error: err.Error()})
		return
	}
	c.JSON(http.StatusOK, models.ProbeResponse{
		Stdout:   result.Stdout,
		Stderr:   result.Stderr,
		ExitCode: result.ExitCode,
		Heard:    result.Heard,
		Answers:  result.Answers,
	})
}
