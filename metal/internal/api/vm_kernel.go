package api

import (
	"net/http"

	"github.com/labstack/echo/v5"
)

// kernelRequest is the new kernel of a VM.
type kernelRequest struct {
	Kernel imageArtifactRequest `json:"kernel"`
}

// @Summary Set the virtual machine kernel
// @Description Store a new kernel and restart the VM. The restart is a cold boot, so the VM loses its memory state. A repeat with the same kernel changes nothing. Returns 409 when the VM is not running and in_rescue_mode when rescue mode is enabled.
// @ID setVirtualMachineKernel
// @Tags Virtual machines
// @Accept json
// @Produce json
// @Param id path string true "Virtual machine identifier"
// @Param request body kernelRequest true "Kernel"
// @Success 202 {object} virtualMachineResponse
// @Failure 400 {object} errorResponse
// @Failure 401 {object} errorResponse
// @Failure 404 {object} errorResponse
// @Failure 409 {object} errorResponse
// @Failure 500 {object} errorResponse
// @Router /v1/vms/{id}/kernel [put]
func (s *Server) setVirtualMachineKernel(c *echo.Context) error {
	identifier, err := virtualMachineID(c)
	if err != nil {
		return err
	}
	var request kernelRequest
	if err := decodeJSONRequest(c, &request); err != nil {
		return err
	}
	if !validHTTPURL(request.Kernel.URL) || !validSHA256Digest(request.Kernel.SHA256) {
		return badRequest("kernel URL must use HTTP or HTTPS and kernel SHA-256 must be valid")
	}
	if err := s.virtualMachineManager.SetKernel(c.Request().Context(), identifier, request.Kernel.URL, request.Kernel.SHA256); err != nil {
		return err
	}
	s.wakeReconciler()
	return s.respondWithCurrentVirtualMachine(c, http.StatusAccepted)
}
