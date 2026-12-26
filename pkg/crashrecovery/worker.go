package crashrecovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"time"
)

type workerConfig struct {
	Broker   Broker
	Refund   Refund
	Safe     bool
	Crash    string
	Endpoint string
}

// WorkerMain runs in a dedicated child. The parent holds stdin open at the
// checkpoint. EOF (including parent death) aborts instead of releasing it.
func WorkerMain(input io.Reader, output io.Writer, dsn string) error {
	var cfg workerConfig
	if err := json.NewDecoder(io.LimitReader(input, 16384)).Decode(&cfg); err != nil {
		return errors.New("missing worker configuration")
	}
	if !validCrash(cfg.Crash) || cfg.Broker.Topic != cfg.Refund.ID || cfg.Broker.Group != cfg.Refund.ID || !ledgerSchema.MatchString(cfg.Refund.ID) || cfg.Refund.Cents != 2500 {
		return errors.New("invalid worker configuration")
	}
	if cfg.Endpoint == "" && cfg.Crash == LostResponse {
		return errors.New("missing local refund API")
	}
	if cfg.Endpoint != "" {
		u, err := url.Parse(cfg.Endpoint)
		if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil || u.Path != "/refund" || (cfg.Crash != LostResponse && cfg.Crash != NoCrash) {
			return errors.New("invalid local API configuration")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var offset int64
	emit := func(stage string) error {
		return json.NewEncoder(output).Encode(Attempt{Boundary: stage, Offset: offset})
	}
	barrier := func(stage string) error {
		if cfg.Crash != stage {
			return nil
		}
		if err := emit(stage); err != nil {
			return err
		}
		var ignored [1]byte
		_, _ = input.Read(ignored[:])
		return errors.New("parent did not inject the crash")
	}
	want, _ := json.Marshal(cfg.Refund)
	ledger := Ledger{DSN: dsn, Schema: cfg.Refund.ID}
	deferWrite := cfg.Crash == EarlyAck && !cfg.Safe
	err := cfg.Broker.Consume(ctx, func(o int64, payload []byte) error {
		offset = o
		if offset != 0 || !bytes.Equal(want, payload) {
			return errors.New("unexpected delivery")
		}
		if cfg.Endpoint != "" {
			lost, err := postRefund(ctx, cfg.Endpoint, payload)
			if err != nil {
				return err
			}
			if lost {
				if cfg.Crash != LostResponse {
					return errors.New("unexpected response loss")
				}
				return barrier(LostResponse)
			}
			if cfg.Crash == LostResponse {
				return errors.New("response unexpectedly delivered")
			}
			return nil
		}
		if deferWrite {
			// The broken worker acknowledges delivery before doing the work.
			return nil
		}
		if cfg.Crash == LostDBResponse {
			if err := ledger.ApplyLostReceipt(ctx, cfg.Refund.ID, cfg.Refund.Cents, cfg.Safe); err != nil {
				return err
			}
			return barrier(LostDBResponse)
		}
		err := ledger.Apply(ctx, cfg.Refund.ID, cfg.Refund.Cents, cfg.Safe, func() error { return barrier(BeforeCommit) })
		if err != nil {
			return err
		}
		return barrier(AfterCommit)
	})
	if err != nil {
		return err
	}
	// Consume returns only after the broker confirms the offset commit.
	// Both controls stop here. Only the safe worker has written the refund.
	if err := barrier(EarlyAck); err != nil {
		return err
	}
	if deferWrite {
		if err := ledger.Apply(ctx, cfg.Refund.ID, cfg.Refund.Cents, cfg.Safe, nil); err != nil {
			return err
		}
	}
	return emit("acknowledged")
}

func executeWorker(ctx context.Context, cfg workerConfig, dsn string) (Attempt, error) {
	bin, err := os.Executable()
	if err != nil {
		return Attempt{}, errors.New("worker executable unavailable")
	}
	cmd := exec.CommandContext(ctx, bin, "infra", "_worker")
	cmd.Env = append(os.Environ(), "INFERNOSIM_POSTGRES_DSN="+dsn)
	return supervise(cmd, cfg)
}

func supervise(cmd *exec.Cmd, cfg workerConfig) (a Attempt, err error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return a, errors.New("worker input unavailable")
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return a, errors.New("worker output unavailable")
	}
	defer stdout.Close()
	if err := cmd.Start(); err != nil {
		return a, errors.New("cannot start worker")
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	if err := json.NewEncoder(stdin).Encode(cfg); err != nil {
		return a, errors.New("worker setup failed")
	}
	if err := json.NewDecoder(io.LimitReader(stdout, 4096)).Decode(&a); err != nil {
		return Attempt{}, errors.New("worker exited before the expected checkpoint")
	}
	if cfg.Crash != NoCrash {
		if a.Boundary != cfg.Crash || a.Offset != 0 {
			return Attempt{}, errors.New("expected crash boundary not reached")
		}
		if err := cmd.Process.Kill(); err != nil {
			return Attempt{}, errors.New("worker kill not confirmed")
		}
		err := cmd.Wait()
		waited = true
		var exit *exec.ExitError
		if !errors.As(err, &exit) || (runtime.GOOS != "windows" && exit.ExitCode() != -1) {
			return Attempt{}, errors.New("worker exited without forced termination")
		}
		a.Killed = true
	} else {
		err := cmd.Wait()
		waited = true
		if err != nil || a.Boundary != "acknowledged" {
			return Attempt{}, errors.New("worker did not acknowledge the record")
		}
	}
	return a, nil
}
