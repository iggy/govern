package mesh

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// queryDomain separates job query signatures from commands and auth records.
const queryDomain = "govern/job-query/v1\x00"

// jobIDPattern restricts job IDs to names that are safe as file names.
var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func validJobID(id string) bool { return jobIDPattern.MatchString(id) }

// ErrUnknownJob is returned when a node has no record of a job.
var ErrUnknownJob = errors.New("unknown job")

// JobQuery asks for a job's state and output. Job output can be sensitive
// (facts, command output), so reading it takes a trusted operator's
// signature, just like running a command. Queries only read, so there is no
// replay cache: replaying one within the clock window returns the same job's
// output, which whoever captured the query was relaying anyway.
type JobQuery struct {
	Cluster   string    `json:"cluster"`
	Operator  string    `json:"operator"`
	Timestamp time.Time `json:"timestamp"`
	// JobID names the job; empty lists the jobs the node dispatched.
	JobID string `json:"job_id,omitempty"`
}

// SignedJobQuery is a JobQuery as it travels. []byte, not json.RawMessage, for
// the same reason as SignedMemberRecord.
type SignedJobQuery struct {
	Query     []byte `json:"query"`
	Signature []byte `json:"signature"`
}

// SignJobQuery fills in Operator, and Timestamp if unset, then signs. q.Cluster
// must be set.
func SignJobQuery(q JobQuery, key ed25519.PrivateKey) (*SignedJobQuery, error) {
	if q.Cluster == "" {
		return nil, errors.New("query has no cluster")
	}
	if q.Timestamp.IsZero() {
		q.Timestamp = time.Now().UTC()
	}
	q.Operator = OperatorIDOf(key)
	data, err := json.Marshal(q)
	if err != nil {
		return nil, fmt.Errorf("marshal query: %w", err)
	}
	sig := ed25519.Sign(key, append([]byte(queryDomain), data...))
	return &SignedJobQuery{Query: data, Signature: sig}, nil
}

// Open checks the signature against the operator named in the query and
// returns it. Trust, cluster and timestamp are checked by commandVerifier.
func (s *SignedJobQuery) Open() (JobQuery, error) {
	var q JobQuery
	if s == nil {
		return q, errors.New("no query")
	}
	if err := json.Unmarshal(s.Query, &q); err != nil {
		return q, fmt.Errorf("decode query: %w", err)
	}
	if err := verifyOperatorSig(q.Operator, queryDomain, s.Query, s.Signature); err != nil {
		return q, err
	}
	return q, nil
}

// verifyQuery checks a query's signature, cluster, operator trust and
// timestamp.
func (v *commandVerifier) verifyQuery(s *SignedJobQuery) (JobQuery, error) {
	q, err := s.Open()
	if err != nil {
		return q, err
	}
	if q.Cluster != v.cluster {
		return q, fmt.Errorf("%w: query is for %q", ErrWrongCluster, q.Cluster)
	}
	if !v.trusts(q.Operator) {
		return q, fmt.Errorf("%w: %s", ErrUntrustedOperator, q.Operator)
	}
	if q.JobID != "" && !validJobID(q.JobID) {
		return q, errors.New("invalid job id")
	}
	if d := v.now().Sub(q.Timestamp); d > commandMaxSkew || d < -commandMaxSkew {
		return q, fmt.Errorf("%w: off by %s", ErrCommandExpired, d.Round(time.Second))
	}
	return q, nil
}
