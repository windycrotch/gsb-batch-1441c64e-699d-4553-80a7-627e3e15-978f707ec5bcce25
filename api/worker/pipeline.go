package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"strconv"
	"sync"
	"time"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/encoder"
	"github.com/alfg/openencoder/api/helpers"
	"github.com/alfg/openencoder/api/jobs"
	"github.com/alfg/openencoder/api/net"
	"github.com/alfg/openencoder/api/notify"
	"github.com/alfg/openencoder/api/types"
)

// pipelineStage is the production implementation of jobs.Stage. It performs the
// actual download/probe/encode/upload work.
type pipelineStage struct {
	db *data.Data
}

func newPipelineStage(db *data.Data) *pipelineStage {
	return &pipelineStage{db: db}
}

// Download fetches the job source, either via a presigned URL (S3 streaming) or
// by downloading it to the local work directory.
func (s *pipelineStage) Download(job *types.Job) error {
	storageDriver, err := s.db.Settings.GetSetting(types.StorageDriver)
	if err != nil {
		return err
	}

	s3Streaming, err := s.db.Settings.GetSetting(types.S3Streaming)
	if err != nil {
		return err
	}

	// Prepare the temporary source/destination directories for this job. They
	// are removed by Cleanup on every terminal path.
	job.LocalSource = helpers.CreateLocalSourcePath(
		config.Get().WorkDirectory, job.Source, job.GUID)

	if s3Streaming.Value == "enabled" && storageDriver.Value == "s3" {
		log.Info("generating a presigned URL")
		presigned, err := net.GetPresignedURL(*job)
		if err != nil {
			return err
		}
		job.Source = presigned
		return nil
	}

	log.Info("running download task for: ", storageDriver.Value)
	if err := net.Download(*job); err != nil {
		return err
	}
	job.Source = job.LocalSource
	return nil
}

// Probe runs ffprobe and returns the serialized probe data.
func (s *pipelineStage) Probe(job types.Job) (string, error) {
	log.Info("running probe task")

	f := encoder.FFProbe{}
	probeData, err := f.Run(job.Source)
	if err != nil {
		return "", err
	}
	return marshalProbe(probeData)
}

func marshalProbe(p *encoder.FFProbeResponse) (string, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalProbe(probeJSON string) (*encoder.FFProbeResponse, error) {
	p := &encoder.FFProbeResponse{}
	if err := json.Unmarshal([]byte(probeJSON), p); err != nil {
		return nil, err
	}
	return p, nil
}

// Encode runs ffmpeg for the job. The cancelled callback is polled so a cancel
// request stops the encoder promptly.
func (s *pipelineStage) Encode(job types.Job, probeJSON string, cancelled func() bool) error {
	log.Info("running encode task")

	// A cancel may have landed between the guarded transition into encoding and
	// this call. Do not start ffmpeg at all in that case.
	if cancelled() {
		return jobs.ErrCancelled
	}

	p, err := s.db.Presets.GetPresetByName(job.Preset)
	if err != nil {
		return err
	}
	dest := path.Dir(job.LocalSource) + "/dst/" + p.Output

	if err := s.db.Jobs.UpdateEncodeOptionsByID(job.EncodeID, p.Data); err != nil {
		return err
	}

	probeData, err := unmarshalProbe(probeJSON)
	if err != nil {
		return err
	}

	f := encoder.NewFFmpeg()
	stop := make(chan struct{})
	var stopOnce sync.Once

	// Poll cancellation and kill ffmpeg once it flips. Cancel is safe to call
	// before the process has started: it records the flag, and Run checks it
	// immediately after starting the process.
	go func() {
		ticker := time.NewTicker(CancelPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if cancelled() {
					f.Cancel()
					stopOnce.Do(func() { close(stop) })
					return
				}
			}
		}
	}()

	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		trackEncodeProgress(job.GUID, job.EncodeID, probeData, f)
	}()

	err = f.Run(job.Source, dest, p.Data)
	stopOnce.Do(func() { close(stop) })
	<-progressDone

	if err != nil {
		if cancelled() || errors.Is(err, encoder.ErrCancelled) {
			return jobs.ErrCancelled
		}
		return err
	}

	// A cancel may have arrived while the final frames were written.
	if cancelled() {
		return jobs.ErrCancelled
	}
	return nil
}

// Upload uploads the encoded output to the configured storage driver.
func (s *pipelineStage) Upload(job types.Job) error {
	log.Info("running upload task")

	if err := net.Upload(job); err != nil {
		return err
	}
	s.db.Jobs.UpdateTransferProgressByID(job.EncodeID, 100)
	return nil
}

// Cleanup removes the job's temporary working directory.
func (s *pipelineStage) Cleanup(job types.Job) error {
	tmpPath := helpers.GetTmpPath(config.Get().WorkDirectory, job.GUID)
	if err := os.RemoveAll(tmpPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func sendSlackAlert(webhook string, job types.Job) error {
	message := fmt.Sprintf(AlertMessageFormat, job.GUID, job.Preset, job.Source, job.Destination)
	return notify.SendSlackMessage(webhook, message)
}

// trackEncodeProgress periodically writes encode progress to the database while
// ffmpeg is running. It must not stop ffmpeg itself: cancellation is handled by
// the poller in Encode.
func trackEncodeProgress(guid string, encodeID int64, p *encoder.FFProbeResponse, f *encoder.FFmpeg) {
	db := data.New()
	ticker := time.NewTicker(ProgressInterval)
	defer ticker.Stop()

	for {
		select {
		case <-f.ProgressDone():
			return
		case <-ticker.C:
		}

		snap := f.Snapshot()

		// Do not write progress for a job that is no longer ours.
		status, _, err := db.Jobs.GetJobStatusAndAttemptByGUID(guid)
		if err != nil || !types.IsActiveStatus(status) {
			continue
		}

		totalFrames := 0
		if len(p.Streams) > 0 {
			totalFrames, _ = strconv.Atoi(p.Streams[0].NbFrames)
		}
		if totalFrames != 0 {
			pct := math.Round((float64(snap.Frame)/float64(totalFrames))*10000) / 100
			log.Infof("progress: %d / %d - %0.2f%%", snap.Frame, totalFrames, pct)
			db.Jobs.UpdateEncodeProgressByID(encodeID, pct, snap.Speed, snap.FPS)
		} else {
			db.Jobs.UpdateEncodeProgressByID(encodeID, 0, snap.Speed, snap.FPS)
		}
	}
}
