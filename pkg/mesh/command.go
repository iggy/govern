package mesh

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

// commandDomain separates command signatures from auth record signatures.
const commandDomain = "govern/command/v1\x00"

const (
	// commandMaxSkew is how far a command's timestamp may be from the
	// receiver's clock. Generous, because homelab clocks drift; replays
	// inside the window are caught by the replay cache.
	commandMaxSkew = 10 * time.Minute
)

// Errors returned when a command is refused.
var (
	ErrUntrustedOperator = errors.New("command signed by an operator this node does not trust")
	ErrCommandExpired    = errors.New("command timestamp is outside the allowed window (check clocks)")
	ErrCommandReplayed   = errors.New("command already received (replay)")
)

// SignedCommand is a Command as it travels: the exact signed JSON bytes plus
// the operator's signature. []byte, not json.RawMessage, for the same reason as
// SignedMemberRecord.
type SignedCommand struct {
	Command   []byte `json:"command"`
	Signature []byte `json:"signature"`
}

// SignCommand fills in Operator, and ID and Timestamp if unset, then signs.
// cmd.Cluster must be set.
func SignCommand(cmd Command, key ed25519.PrivateKey) (*SignedCommand, error) {
	if cmd.Cluster == "" {
		return nil, errors.New("command has no cluster")
	}
	if cmd.ID == "" {
		cmd.ID = uuid.New().String()
	}
	if cmd.Timestamp.IsZero() {
		cmd.Timestamp = time.Now().UTC()
	}
	cmd.Operator = OperatorIDOf(key)
	data, err := json.Marshal(cmd)
	if err != nil {
		return nil, fmt.Errorf("marshal command: %w", err)
	}
	sig := ed25519.Sign(key, append([]byte(commandDomain), data...))
	return &SignedCommand{Command: data, Signature: sig}, nil
}

// Open checks the signature against the operator named in the command and
// returns it. Whether that operator is trusted, the cluster, the timestamp and
// replays are checked by commandVerifier.
func (s *SignedCommand) Open() (Command, error) {
	var cmd Command
	if s == nil {
		return cmd, errors.New("no command")
	}
	if err := json.Unmarshal(s.Command, &cmd); err != nil {
		return cmd, fmt.Errorf("decode command: %w", err)
	}
	if err := verifyOperatorSig(cmd.Operator, commandDomain, s.Command, s.Signature); err != nil {
		return cmd, err
	}
	return cmd, nil
}

// commandVerifier decides whether a node acts on a signed command.
type commandVerifier struct {
	cluster string
	trusts  func(operatorID string) bool
	now     func() time.Time

	mu   sync.Mutex
	seen map[string]time.Time // command ID -> when to forget it
}

func newCommandVerifier(cluster string, trusts func(string) bool) *commandVerifier {
	return &commandVerifier{cluster: cluster, trusts: trusts, now: time.Now, seen: map[string]time.Time{}}
}

// verify checks signature, cluster, operator trust and timestamp. It does not
// touch the replay cache, so a dispatching node can check a command before
// forwarding it and still execute it itself.
func (v *commandVerifier) verify(s *SignedCommand) (Command, error) {
	cmd, err := s.Open()
	if err != nil {
		return cmd, err
	}
	if cmd.Cluster != v.cluster {
		return cmd, fmt.Errorf("%w: command is for %q", ErrWrongCluster, cmd.Cluster)
	}
	if !v.trusts(cmd.Operator) {
		return cmd, fmt.Errorf("%w: %s", ErrUntrustedOperator, cmd.Operator)
	}
	if !validJobID(cmd.ID) {
		return cmd, errors.New("command id missing, too long, or not [A-Za-z0-9._-]")
	}
	if cmd.MaxRuntime < 0 {
		return cmd, errors.New("negative max runtime")
	}
	if d := v.now().Sub(cmd.Timestamp); d > commandMaxSkew || d < -commandMaxSkew {
		return cmd, fmt.Errorf("%w: off by %s", ErrCommandExpired, d.Round(time.Second))
	}
	return cmd, nil
}

// accept is verify plus the replay check: each command ID is executed at most
// once per node (while this process runs).
func (v *commandVerifier) accept(s *SignedCommand) (Command, error) {
	cmd, err := v.verify(s)
	if err != nil {
		return cmd, err
	}
	now := v.now()
	v.mu.Lock()
	defer v.mu.Unlock()
	for id, until := range v.seen {
		if now.After(until) {
			delete(v.seen, id)
		}
	}
	if _, dup := v.seen[cmd.ID]; dup {
		return cmd, ErrCommandReplayed
	}
	// a command stays acceptable until Timestamp+skew, so remember it at
	// least that long
	v.seen[cmd.ID] = cmd.Timestamp.Add(commandMaxSkew + time.Minute)
	return cmd, nil
}
