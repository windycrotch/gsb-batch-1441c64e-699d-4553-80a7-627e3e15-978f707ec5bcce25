package server

import (
	"errors"
	"net/http"
	"strconv"
	"sync"

	"github.com/alfg/openencoder/api/jobs"
	"github.com/alfg/openencoder/api/types"
	"github.com/gin-gonic/gin"
	"github.com/rs/xid"
)

type request struct {
	Preset      string `json:"preset" binding:"required"`
	Source      string `json:"source" binding:"required"`
	Destination string `json:"dest" binding:"required"`
}

type updateRequest struct {
	Status string `json:"status"`
}

type response struct {
	Message string     `json:"message"`
	Status  int        `json:"status"`
	Job     *types.Job `json:"job"`
}

func createJobHandler(c *gin.Context) {
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	// Decode json.
	var json request
	if err := c.ShouldBindJSON(&json); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Create the job and push it to the work queue. The job is persisted before
	// the queue message is sent; if enqueueing fails the job is marked failed
	// instead of being left queued with no worker.
	job, err := jobs.Create(jobStore(), jobQueue(), jobs.CreateRequest{
		GUID:        xid.New().String(),
		Preset:      json.Preset,
		Source:      json.Source,
		Destination: json.Destination,
	})
	if err != nil {
		log.Info(err)
		status := http.StatusInternalServerError
		if errors.Is(err, jobs.ErrEnqueueFailed) {
			status = http.StatusServiceUnavailable
		}
		c.JSON(status, gin.H{
			"status":  status,
			"message": err.Error(),
		})
		return
	}

	// Create response.
	resp := response{
		Message: "Job created",
		Status:  http.StatusCreated,
		Job:     job,
	}
	c.JSON(http.StatusCreated, resp)
}

func getJobsHandler(c *gin.Context) {
	page := c.DefaultQuery("page", "1")
	count := c.DefaultQuery("count", "10")
	pageInt, _ := strconv.Atoi(page)
	countInt, _ := strconv.Atoi(count)

	if page == "0" {
		pageInt = 1
	}

	var wg sync.WaitGroup
	var jobsList *[]types.Job
	var jobsCount int

	db := jobData()
	wg.Add(1)
	go func() {
		jobsList = db.Jobs.GetJobs((pageInt-1)*countInt, countInt)
		wg.Done()
	}()

	wg.Add(1)
	go func() {
		jobsCount = db.Jobs.GetJobsCount()
		wg.Done()
	}()
	wg.Wait()

	c.JSON(http.StatusOK, gin.H{
		"count": jobsCount,
		"items": jobsList,
	})
}

func getJobsByIDHandler(c *gin.Context) {
	id := c.Param("id")
	jobInt, _ := strconv.Atoi(id)

	job, err := jobStore().GetJobByID(int64(jobInt))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"status":  http.StatusNotFound,
			"message": "Job does not exist",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status": http.StatusOK,
		"job":    job,
	})
}

func updateJobByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	// Decode json.
	var json updateRequest
	if err := c.ShouldBindJSON(&json); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	job, err := jobStore().GetJobByID(int64(id))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"status":  http.StatusNotFound,
			"message": "Job does not exist",
		})
		return
	}

	if json.Status == "" {
		c.JSON(http.StatusOK, job)
		return
	}

	// Explicit status updates are restricted to terminal states so they cannot
	// bypass the cancel/restart lifecycle. The update is guarded by the job's
	// current attempt, so an in-flight worker cannot overwrite it.
	result, err := jobs.SetStatus(jobStore(), int64(id), json.Status)
	if err != nil {
		if errors.Is(err, jobs.ErrJobNotFound) {
			c.JSON(http.StatusNotFound, gin.H{
				"status":  http.StatusNotFound,
				"message": "Job does not exist",
			})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{
			"status":  http.StatusBadRequest,
			"message": err.Error(),
		})
		return
	}

	code := http.StatusOK
	if !result.Applied {
		code = http.StatusConflict
	}
	updated, _ := jobStore().GetJobByID(int64(id))
	c.JSON(code, gin.H{
		"status":          code,
		"job_status":      result.Status,
		"previous_status": result.PreviousStatus,
		"applied":         result.Applied,
		"message":         result.Reason,
		"job":             updated,
	})
}

func getJobStatusByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))

	status, err := jobStore().GetJobStatusByID(int64(id))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"status":  http.StatusNotFound,
			"message": "Job does not exist",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":     http.StatusOK,
		"job_status": status,
	})
}

func cancelJobByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	result, err := jobs.Cancel(jobStore(), int64(id))
	if err != nil {
		if errors.Is(err, jobs.ErrJobNotFound) {
			c.JSON(http.StatusNotFound, gin.H{
				"status":  http.StatusNotFound,
				"message": "Job does not exist",
			})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{
			"status":  http.StatusInternalServerError,
			"message": "failed to cancel job",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":          http.StatusOK,
		"job_status":      result.Status,
		"cancelled":       result.Cancelled,
		"previous_status": result.PreviousStatus,
		"message":         result.Reason,
	})
}

func restartJobByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	result, err := jobs.Restart(jobStore(), jobQueue(), int64(id))
	if err != nil {
		if errors.Is(err, jobs.ErrJobNotFound) {
			c.JSON(http.StatusNotFound, gin.H{
				"status":  http.StatusNotFound,
				"message": "Job does not exist",
			})
			return
		}
		if errors.Is(err, jobs.ErrEnqueueFailed) {
			// The job was reverted to its previous status, so it is not stuck.
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status":          http.StatusServiceUnavailable,
				"job_status":      result.Status,
				"previous_status": result.PreviousStatus,
				"message":         result.Reason,
			})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{
			"status":  http.StatusInternalServerError,
			"message": "failed to restart job",
		})
		return
	}

	code := http.StatusOK
	if !result.Started {
		code = http.StatusConflict
	}
	c.JSON(code, gin.H{
		"status":          code,
		"job_status":      result.Status,
		"started":         result.Started,
		"previous_status": result.PreviousStatus,
		"message":         result.Reason,
	})
}
