package ada

import "time"

type recoveryAction uint8

const (
	stopRecovery recoveryAction = iota
	retryRequest
	retryTooLate
	compactRequest
	continueOutput
	nudgeEmpty
)

type recoveryEvent uint8

const (
	requestFailed recoveryEvent = iota
	contextExceeded
	outputClipped
	emptyReply
)

type recoveryState struct {
	cancelled bool
	attempts  int
	after     time.Duration
}

func (s recoveryState) next(event recoveryEvent) recoveryAction {
	if s.cancelled {
		return stopRecovery
	}
	switch event {
	case requestFailed:
		if s.attempts >= maxModelAttempts {
			return stopRecovery
		}
		if s.after > 5*time.Minute {
			return retryTooLate
		}
		return retryRequest
	case contextExceeded:
		if s.attempts < 2 {
			return compactRequest
		}
	case outputClipped:
		if s.attempts < maxOutputCutoffs {
			return continueOutput
		}
	case emptyReply:
		if s.attempts == 0 {
			return nudgeEmpty
		}
	}
	return stopRecovery
}

func (s recoveryState) backoff(jitter time.Duration) time.Duration {
	delay := min(time.Second<<(s.attempts-1), time.Minute)
	if s.after > 0 {
		delay = s.after
	} else {
		jitter = -jitter
	}
	return delay + (delay/time.Millisecond*jitter/100)*time.Millisecond
}
