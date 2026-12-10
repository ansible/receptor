//go:build !no_workceptor
// +build !no_workceptor

package workceptor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ansible/receptor/pkg/logger"
	"github.com/ansible/receptor/pkg/netceptor"
	"github.com/ansible/receptor/pkg/utils"
)

const errMsgRemoteExtraDataMissing = "remote ExtraData missing"

// closeFile closes a file. It is a package variable so tests can simulate a
// close error on the paths that log one.
var closeFile = func(f *os.File) error { return f.Close() }

// closeConn closes a connection via its CloseConnection method. It is a
// package variable so tests can simulate a close error on the paths that log
// one.
var closeConn = func(conn net.Conn) error {
	return conn.(interface{ CloseConnection() error }).CloseConnection()
}

// marshalWorkResultsCommand encodes the results command sent by
// monitorRemoteStdout. It is a package variable so tests can simulate an
// encoding error on the path that logs one.
var marshalWorkResultsCommand = json.Marshal

// writeWorkResultsCommand writes the results command sent by
// monitorRemoteStdout. It is a package variable so tests can simulate a write
// error on the path that logs one.
var writeWorkResultsCommand = func(conn net.Conn, b []byte) (int, error) { return conn.Write(b) }

// remoteUnit implements the WorkUnit interface for the Receptor remote worker plugin.
type remoteUnit struct {
	BaseWorkUnitForWorkUnit
	topJC  *utils.JobContext
	logger *logger.ReceptorLogger
}

// baseLogger returns the logger bound at construction (carrying node_id), or
// the netceptor logger as a fallback for units built without one. Units built
// with neither get a fresh logger, which only happens in white-box tests.
func (rw *remoteUnit) baseLogger() *logger.ReceptorLogger {
	if rw.logger != nil {
		return rw.logger
	}
	if w := rw.GetWorkceptor(); w != nil && w.nc != nil {
		return w.nc.GetLogger()
	}

	return logger.NewReceptorLogger()
}

// remoteNode returns the node this unit talks to, or "" if the unit status
// does not carry RemoteExtraData yet.
func (rw *remoteUnit) remoteNode() string {
	rw.GetStatusLock().RLock()
	defer rw.GetStatusLock().RUnlock()

	if red, ok := rw.GetStatusCopy().ExtraData.(*RemoteExtraData); ok {
		return red.RemoteNode
	}

	return ""
}

// loggerFor returns a logger carrying node_id and, when remoteNode is known,
// remote_id, so a line about a specific peer identifies it. Call sites that
// already hold the remote node (for example from the status they just read)
// use this directly; remoteLogger is the convenience form for the rest.
func (rw *remoteUnit) loggerFor(remoteNode string) *logger.ReceptorLogger {
	if remoteNode == "" {
		return rw.baseLogger()
	}

	return rw.baseLogger().WithRemoteID(remoteNode)
}

// remoteLogger is loggerFor using the unit's current remote node. It reads the
// status under lock, so it is for call sites that do not already have the node.
func (rw *remoteUnit) remoteLogger() *logger.ReceptorLogger {
	return rw.loggerFor(rw.remoteNode())
}

// RemoteExtraData is the content of the ExtraData JSON field for a remote work unit.
type RemoteExtraData struct {
	RemoteNode     string
	RemoteWorkType string
	RemoteParams   map[string]string
	RemoteUnitID   string
	RemoteStarted  bool
	Adopted        bool
	LocalCancelled bool
	LocalReleased  bool
	SignWork       bool
	TLSClient      string
	Expiration     time.Time
}

type actionFunc func(context.Context, net.Conn, *bufio.Reader) error

// ConnectToRemote establishes a control socket connection to a remote node.
func (rw *remoteUnit) ConnectToRemote(ctx context.Context) (net.Conn, *bufio.Reader, error) {
	status := rw.Status()
	red, ok := status.ExtraData.(*RemoteExtraData)
	if !ok {
		return nil, nil, errors.New(errMsgRemoteExtraDataMissing)
	}
	tlsConfig, err := rw.GetWorkceptor().nc.GetClientTLSConfig(red.TLSClient, red.RemoteNode, netceptor.ExpectedHostnameTypeReceptor)
	if err != nil {
		return nil, nil, err
	}
	conn, err := rw.GetWorkceptor().nc.DialContext(ctx, red.RemoteNode, "control", tlsConfig)
	if err != nil {
		return nil, nil, err
	}
	reader := bufio.NewReader(conn)
	ctxChild, ctxCancel := context.WithTimeout(ctx, 5*time.Second)
	defer ctxCancel()

	hello, err := utils.ReadStringContext(ctxChild, reader, '\n')
	if err != nil {
		conn.CloseConnection()

		return nil, nil, err
	}
	if !strings.Contains(hello, red.RemoteNode) {
		conn.CloseConnection()

		return nil, nil, fmt.Errorf("while expecting node ID %s, got message: %s", red.RemoteNode,
			strings.TrimRight(hello, "\n"))
	}

	return conn, reader, nil
}

// getCryptoErrorDetail checks if an error is a crypto-related error and returns
// a detailed error message if it is, or an empty string if it's not.
func getCryptoErrorDetail(errStr string) string {
	if strings.Contains(errStr, "CRYPTO_BUFFER_EXCEEDED") {
		return fmt.Sprintf("QUIC crypto buffer exceeded. CA bundle may be too large (limit: 16KB). See KCS 7129200: %s", errStr)
	}
	if strings.Contains(errStr, "CRYPTO_ERROR") {
		return fmt.Sprintf("TLS error connecting to remote service: %s", errStr)
	}

	return ""
}

// clearStaleConnectionDetail removes a transient "Connection to ..." message left by a
// previous retry so it does not persist on a unit that ends up completing successfully.
func (rw *remoteUnit) clearStaleConnectionDetail() {
	rw.UpdateFullStatus(func(status *StatusFileData) {
		if strings.HasPrefix(status.Detail, "Connection to ") {
			status.Detail = ""
		}
	})
}

// handleConnectionError logs the error and updates unit status. Returns true when the
// error is fatal (crypto) and the caller should stop retrying.
func (rw *remoteUnit) handleConnectionError(err error) bool {
	remoteNode := rw.remoteNode()
	log := rw.loggerFor(remoteNode)
	log.Info("Connection to %s failed with error: %s", remoteNode, err)
	errStr := err.Error()

	detail := getCryptoErrorDetail(errStr)
	if detail != "" {
		shouldExit := false
		rw.UpdateFullStatus(func(status *StatusFileData) {
			status.Detail = detail
			if red, ok := status.ExtraData.(*RemoteExtraData); ok && !red.RemoteStarted {
				shouldExit = true
				status.State = WorkStateFailed
			}
		})
		if shouldExit {
			log.Error("%s", detail)
		}

		return shouldExit
	}

	rw.surfaceRetryableError(errStr)

	return false
}

// surfaceRetryableError writes a connection-failure message into the unit's Detail so
// that a client polling the status can distinguish a stalled transfer from a slow one.
// The message clears itself: monitorRemoteStatus overwrites Detail on the next
// successful poll, and clearStaleConnectionDetail clears it on reconnect.
func (rw *remoteUnit) surfaceRetryableError(errStr string) {
	rw.UpdateFullStatus(func(status *StatusFileData) {
		// Don't overwrite a terminal result with a transient connection failure.
		if status.State == WorkStateSucceeded || status.State == WorkStateFailed || status.State == WorkStateCanceled {
			return
		}
		remoteNode := "remote node"
		if red, ok := status.ExtraData.(*RemoteExtraData); ok {
			remoteNode = red.RemoteNode
		}
		newDetail := fmt.Sprintf("Connection to %s failed: %s", remoteNode, errStr)
		if status.Detail == newDetail {
			return
		}
		status.Detail = newDetail
	})
}

// GetConnection retries connectToRemote until connected or the context expires.
func (rw *remoteUnit) GetConnection(ctx context.Context) (net.Conn, *bufio.Reader) {
	connectDelay := utils.NewIncrementalDuration(SuccessWorkSleep, MaxWorkSleep, 1.5)
	for {
		conn, reader, err := rw.ConnectToRemote(ctx)
		if err == nil {
			rw.clearStaleConnectionDetail()

			return conn, reader
		}
		if rw.handleConnectionError(err) {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-connectDelay.NextTimeout():
		}
	}
}

// connectAndRun makes a single attempt to connect to a remote node and runs an action function.
func (rw *remoteUnit) connectAndRun(ctx context.Context, action actionFunc) error {
	conn, reader, err := rw.ConnectToRemote(ctx)
	if err != nil {
		return utils.WrapErrorWithKind(err, "connection")
	}

	return action(ctx, conn, reader)
}

// getConnectionAndRun retries connecting to a host and, once the connection succeeds, runs an action function.
// If firstTimeSync is true, a single attempt is made on the calling goroutine. If the initial attempt fails to
// connect or firstTimeSync is false, we run return ErrPending to the caller.
func (rw *remoteUnit) getConnectionAndRun(ctx context.Context, firstTimeSync bool, action actionFunc, failure func()) error {
	if firstTimeSync {
		err := rw.connectAndRun(ctx, action)
		if err == nil {
			return nil
		} else if !utils.ErrorIsKind(err, "connection") {
			return err
		}
	}
	go func() {
		conn, reader := rw.GetConnection(ctx)
		if conn != nil {
			err := action(ctx, conn, reader)
			if err != nil {
				rw.remoteLogger().Error("Error running action function: %s", err)
			}
		} else {
			failure()
		}
	}()

	return ErrPending
}

// StartRemoteUnit makes a single attempt to start a remote unit.
func (rw *remoteUnit) StartRemoteUnit(ctx context.Context, conn net.Conn, reader *bufio.Reader) error {
	defer conn.(interface{ CloseConnection() error }).CloseConnection()
	red := rw.UnredactedStatus().ExtraData.(*RemoteExtraData)
	workSubmitCmd := make(map[string]interface{})
	for k, v := range red.RemoteParams {
		workSubmitCmd[k] = v
	}
	workSubmitCmd["workUnitID"] = rw.ID()
	workSubmitCmd["command"] = "work"
	workSubmitCmd["subcommand"] = "submit"
	workSubmitCmd["node"] = red.RemoteNode
	workSubmitCmd["worktype"] = red.RemoteWorkType
	workSubmitCmd["tlsclient"] = red.TLSClient
	// Carry the signing intent across hops. Without this the receiving node
	// records SignWork=false for forwarded work and drops the signature when it
	// re-submits to the next node. The control protocol requires submit
	// parameters to be strings.
	workSubmitCmd["signwork"] = strconv.FormatBool(red.SignWork)
	if red.SignWork {
		signature, err := rw.GetWorkceptor().createSignature(red.RemoteNode)
		if err != nil {
			return err
		}
		workSubmitCmd["signature"] = signature
	}
	wscBytes, err := json.Marshal(workSubmitCmd)
	if err != nil {
		return fmt.Errorf("error constructing work submit command: %s", err)
	}
	_, err = conn.Write(wscBytes)
	if err == nil {
		_, err = conn.Write([]byte("\n"))
	}
	if err != nil {
		return fmt.Errorf("write error sending to %s: %s", red.RemoteNode, err)
	}
	response, err := utils.ReadStringContext(ctx, reader, '\n')
	if err != nil {
		return fmt.Errorf("read error reading from %s: %s", red.RemoteNode, err)
	}
	submitIDRegex := regexp.MustCompile(`with ID ([a-zA-Z0-9]+)\.`)
	match := submitIDRegex.FindSubmatch([]byte(response))
	if match == nil || len(match) != 2 {
		return fmt.Errorf("could not parse response: %s", strings.TrimRight(response, "\n"))
	}
	red.RemoteUnitID = string(match[1])
	rw.UpdateFullStatus(func(status *StatusFileData) {
		ed := status.ExtraData.(*RemoteExtraData)
		ed.RemoteUnitID = red.RemoteUnitID
	})
	stdin, err := os.Open(path.Join(rw.UnitDir(), "stdin"))
	if err != nil {
		return fmt.Errorf("error opening stdin file: %s", err)
	}
	defer func() {
		err := closeFile(stdin)
		if err != nil {
			rw.loggerFor(red.RemoteNode).Error("Error closing %s: %s", path.Join(rw.UnitDir(), "stdin"), err)
		}
	}()
	_, err = io.Copy(conn, stdin)
	if err != nil {
		return fmt.Errorf("error sending stdin file: %s", err)
	}
	err = conn.Close()
	if err != nil {
		return fmt.Errorf("error closing stdin file: %s", err)
	}
	response, err = utils.ReadStringContext(ctx, reader, '\n')
	if err != nil {
		return fmt.Errorf("read error reading from %s: %s", red.RemoteNode, err)
	}
	resultErrorRegex := regexp.MustCompile("ERROR: (.*)")
	match = resultErrorRegex.FindSubmatch([]byte(response))
	if match != nil {
		return fmt.Errorf("error from remote: %s", match[1])
	}
	rw.UpdateFullStatus(func(status *StatusFileData) {
		ed := status.ExtraData.(*RemoteExtraData)
		ed.RemoteStarted = true
	})

	return nil
}

// cancelOrReleaseRemoteUnit makes a single attempt to cancel or release a remote unit.
func (rw *remoteUnit) cancelOrReleaseRemoteUnit(ctx context.Context, conn net.Conn, reader *bufio.Reader,
	release bool,
) error {
	defer conn.(interface{ CloseConnection() error }).CloseConnection()
	red := rw.Status().ExtraData.(*RemoteExtraData)
	var workCmd string
	if release {
		workCmd = "release"
	} else {
		workCmd = "cancel"
	}
	workSubmitCmd := make(map[string]interface{})
	workSubmitCmd["command"] = "work"
	workSubmitCmd["subcommand"] = workCmd
	workSubmitCmd["unitid"] = red.RemoteUnitID
	if red.SignWork {
		signature, err := rw.GetWorkceptor().createSignature(red.RemoteNode)
		if err != nil {
			return err
		}
		workSubmitCmd["signature"] = signature
	}
	wscBytes, err := json.Marshal(workSubmitCmd)
	if err != nil {
		return fmt.Errorf("error constructing work %s command: %s", workCmd, err)
	}
	wscBytes = append(wscBytes, '\n')
	_, err = conn.Write(wscBytes)
	if err != nil {
		return fmt.Errorf("write error sending to %s: %s", red.RemoteNode, err)
	}
	response, err := utils.ReadStringContext(ctx, reader, '\n')
	if err != nil {
		return fmt.Errorf("read error reading from %s: %s", red.RemoteNode, err)
	}
	if response[:5] == "ERROR" {
		return fmt.Errorf("error cancelling remote unit: %s", response[6:])
	}

	return nil
}

func (rw *remoteUnit) updateRemoteWorkType(currentType, remoteType string) (string, error) {
	if currentType != "" || remoteType == "" {
		return currentType, nil
	}
	persistedType := ""
	rw.UpdateFullStatus(func(status *StatusFileData) {
		ed := status.ExtraData.(*RemoteExtraData)
		if ed.RemoteWorkType == "" {
			ed.RemoteWorkType = remoteType
		}
		persistedType = ed.RemoteWorkType
	})
	if err := rw.LastUpdateError(); err != nil {
		return currentType, err
	}

	return persistedType, nil
}

// IsReleased reports whether the local proxy directory was released.
func (rw *remoteUnit) IsReleased() bool {
	return isReleased(rw.BaseWorkUnitForWorkUnit)
}

// monitorRemoteStatus monitors the remote status file and copies results to the local one.
func (rw *remoteUnit) monitorRemoteStatus(mw *utils.JobContext, forRelease bool) {
	defer func() {
		mw.Cancel()
		mw.WorkerDone()
	}()
	status := rw.Status()
	red, ok := status.ExtraData.(*RemoteExtraData)
	if !ok {
		rw.baseLogger().Error(errMsgRemoteExtraDataMissing)

		return
	}
	remoteNode := red.RemoteNode
	remoteUnitID := red.RemoteUnitID
	remoteWorkType := red.RemoteWorkType
	adopted := red.Adopted
	conn, reader := rw.GetConnection(mw)
	defer func() {
		if conn != nil {
			conn.(interface{ CloseConnection() error }).CloseConnection()
		}
	}()
	if conn == nil {
		return
	}
	writeStatusFailures := 0
	for {
		if conn == nil {
			conn, reader = rw.GetConnection(mw)
			if conn == nil {
				return
			}
		}
		_, err := fmt.Fprintf(conn, "work status %s\n", remoteUnitID)
		if err != nil {
			rw.surfaceRetryableError(err.Error())
			rw.loggerFor(remoteNode).Debug("Write error sending to %s: %s\n", remoteUnitID, err)
			cerr := closeConn(conn)
			if cerr != nil {
				rw.loggerFor(remoteNode).Error("Error closing connection to remote work unit %s: %s", remoteUnitID, cerr)
			}
			conn = nil

			continue
		}
		status, err := utils.ReadStringContext(mw, reader, '\n')
		if err != nil {
			rw.surfaceRetryableError(err.Error())
			rw.loggerFor(remoteNode).Debug("Read error reading from %s: %s\n", remoteNode, err)
			cerr := closeConn(conn)
			if cerr != nil {
				rw.loggerFor(remoteNode).Error("Error closing connection from node %s: %s", remoteNode, cerr)
			}
			conn = nil

			continue
		}
		if status[:5] == "ERROR" {
			if strings.Contains(status, "unknown work unit") {
				rw.loggerFor(remoteNode).Debug("Work unit %s on node %s is gone.\n", remoteUnitID, remoteNode)
				rw.UpdateFullStatus(func(status *StatusFileData) {
					status.State = WorkStateFailed
					status.Detail = "Remote work unit is gone"
				})

				return
			}
			rw.loggerFor(remoteNode).Error("Remote error: %s\n", strings.TrimRight(status[6:], "\n"))

			return
		}
		si := StatusFileData{}
		err = json.Unmarshal([]byte(status), &si)
		if err != nil {
			rw.loggerFor(remoteNode).Error("Error unmarshalling JSON: %s\n", status)

			return
		}
		// Adoption assumes the remote unit is already underway; we never submitted it, so a
		// pending remote will never be started by anyone and the adoption cannot succeed.
		if adopted && si.State == WorkStatePending {
			rw.loggerFor(remoteNode).Error("Adopted work unit %s on node %s has not started.\n", remoteUnitID, remoteNode)
			rw.UpdateFullStatus(func(status *StatusFileData) {
				status.State = WorkStateFailed
				status.Detail = "Adopted remote work unit was never started"
			})

			return
		}
		rw.UpdateBasicStatus(si.State, si.Detail, si.StdoutSize)
		updateErr := rw.LastUpdateError()
		if errors.Is(updateErr, ErrUnitReleased) {
			// The local proxy directory was released; stop monitoring.
			return
		}
		if remoteWorkType == "" && si.WorkType != "" {
			remoteWorkType, updateErr = rw.updateRemoteWorkType(remoteWorkType, si.WorkType)
		}
		if updateErr != nil {
			writeStatusFailures++
			if writeStatusFailures > 3 {
				rw.loggerFor(remoteNode).Error("Exceeded retries for updating status file for work unit %s", rw.ID())

				return
			}
		} else {
			writeStatusFailures = 0
		}
		if sleepOrDone(mw.Done(), 1*time.Second) {
			return
		}
	}
}

// monitorRemoteStdout copies the remote stdout stream to the local buffer.
func (rw *remoteUnit) monitorRemoteStdout(mw *utils.JobContext) {
	defer func() {
		mw.Cancel()
		mw.WorkerDone()
	}()
	firstTime := true
	status := rw.Status()
	red, ok := status.ExtraData.(*RemoteExtraData)
	if !ok {
		rw.baseLogger().Error(errMsgRemoteExtraDataMissing)

		return
	}
	remoteNode := red.RemoteNode
	remoteUnitID := red.RemoteUnitID
	stdout, err := os.OpenFile(rw.StdoutFileName(), os.O_CREATE+os.O_APPEND+os.O_WRONLY, 0o600)
	if err == nil {
		err = stdout.Close()
	}
	if err != nil {
		if rw.IsReleased() || mw.Err() != nil {
			rw.loggerFor(remoteNode).Debug("Stopped opening stdout file %s: %s\n", rw.StdoutFileName(), err)

			return
		}
		rw.loggerFor(remoteNode).Error("Could not open stdout file %s: %s\n", rw.StdoutFileName(), err)

		return
	}
	for {
		if firstTime {
			firstTime = false
			if mw.Err() != nil {
				return
			}
		} else if sleepOrDone(mw.Done(), 1*time.Second) {
			return
		}
		err := rw.Load()
		if err != nil {
			if rw.IsReleased() || mw.Err() != nil {
				rw.loggerFor(remoteNode).Debug("Stopped reading status file %s: %s\n", rw.StatusFileName(), err)

				return
			}
			rw.loggerFor(remoteNode).Error("Could not read status file %s: %s\n", rw.StatusFileName(), err)

			return
		}
		status := rw.Status()
		diskStdoutSize := stdoutSize(rw.UnitDir())
		remoteStdoutSize := status.StdoutSize
		if IsComplete(status.State) && diskStdoutSize >= remoteStdoutSize {
			return
		} else if diskStdoutSize < remoteStdoutSize {
			conn, reader := rw.GetConnection(mw)
			defer func() {
				if conn != nil {
					cerr := closeConn(conn)
					if cerr != nil {
						rw.loggerFor(remoteNode).Error("Error closing connection to %s: %s", remoteUnitID, cerr)
					}
				}
			}()
			if conn == nil {
				return
			}
			workSubmitCmd := make(map[string]interface{})
			workSubmitCmd["command"] = "work"
			workSubmitCmd["subcommand"] = "results"
			workSubmitCmd["unitid"] = remoteUnitID
			workSubmitCmd["startpos"] = diskStdoutSize
			if red.SignWork {
				signature, err := rw.GetWorkceptor().createSignature(red.RemoteNode)
				if err != nil {
					rw.loggerFor(remoteNode).Error("could not create signature to get results")

					return
				}
				workSubmitCmd["signature"] = signature
			}
			wscBytes, err := marshalWorkResultsCommand(workSubmitCmd)
			if err != nil {
				rw.loggerFor(remoteNode).Error("error constructing work results command: %s", err)

				return
			}
			wscBytes = append(wscBytes, '\n')
			_, err = writeWorkResultsCommand(conn, wscBytes)
			if err != nil {
				rw.loggerFor(remoteNode).Warning("Write error sending to %s: %s\n", remoteNode, err)

				continue
			}
			status, err := utils.ReadStringContext(mw, reader, '\n')
			if err != nil {
				rw.loggerFor(remoteNode).Warning("Read error reading from %s: %s\n", remoteNode, err)

				continue
			}
			if !strings.Contains(status, "Streaming results") {
				rw.loggerFor(remoteNode).Warning("Remote node %s did not stream results for unit %s (signwork=%v): %s\n",
					remoteNode, red.RemoteUnitID, red.SignWork, strings.TrimSpace(status))

				continue
			}
			stdout, err := os.OpenFile(rw.StdoutFileName(), os.O_CREATE+os.O_APPEND+os.O_WRONLY, 0o600)
			if err != nil {
				if rw.IsReleased() || mw.Err() != nil {
					rw.loggerFor(remoteNode).Debug("Stopped opening stdout file %s: %s\n", rw.StdoutFileName(), err)

					return
				}
				rw.loggerFor(remoteNode).Error("Could not open stdout file %s: %s\n", rw.StdoutFileName(), err)

				return
			}
			defer func() {
				err := closeFile(stdout)
				if err != nil {
					rw.loggerFor(remoteNode).Error("Error closing %s: %s", rw.StdoutFileName(), err)
				}
			}()
			doneChan := make(chan struct{})
			cancelExited := make(chan struct{})
			go func() {
				defer close(cancelExited)
				select {
				case <-doneChan:
					return
				case <-mw.Done():
					cr, ok := conn.(interface{ CancelRead() })
					if ok {
						cr.CancelRead()
					}
					cerr := closeConn(conn)
					if cerr != nil {
						rw.loggerFor(remoteNode).Error("Error closing connection to %s: %s", remoteUnitID, cerr)
					}

					return
				}
			}()
			_, err = io.Copy(stdout, reader)
			close(doneChan)
			// Wait for the cancellation goroutine to exit so it cannot overlap
			// with the deferred close below or with test cleanup that restores
			// the closeConn hook.
			<-cancelExited
			if err != nil {
				var errmsg string
				if strings.HasSuffix(err.Error(), "error code 499") {
					errmsg = "read operation cancelled"
				} else {
					errmsg = err.Error()
				}
				if rw.IsReleased() || mw.Err() != nil {
					// Cancelling or releasing closed the stream on purpose; the
					// copy error is expected.
					rw.loggerFor(remoteNode).Debug("Stopped copying to stdout file %s: %s\n", rw.StdoutFileName(), errmsg)

					continue
				}
				rw.loggerFor(remoteNode).Warning("Could not copy to stdout file %s: %s\n", rw.StdoutFileName(), errmsg)

				continue
			}
		}
	}
}

// monitorRemoteUnit watches a remote unit on another node and maintains local status.
func (rw *remoteUnit) monitorRemoteUnit(ctx context.Context) {
	subJC := &utils.JobContext{}
	subJC.NewJob(ctx, 2, false)
	go rw.monitorRemoteStatus(subJC, false)
	go rw.monitorRemoteStdout(subJC)
	subJC.Wait()
}

// SetFromParams sets the in-memory state from parameters.
func (rw *remoteUnit) SetFromParams(params map[string]string) error {
	for k, v := range params {
		rw.GetStatusCopy().ExtraData.(*RemoteExtraData).RemoteParams[k] = v
	}

	return nil
}

// Status returns a copy of the status currently loaded in memory.
func (rw *remoteUnit) Status() *StatusFileData {
	status := rw.UnredactedStatus()
	ed, ok := status.ExtraData.(*RemoteExtraData)
	if ok {
		keysToDelete := make([]string, 0)
		for k := range ed.RemoteParams {
			if strings.HasPrefix(strings.ToLower(k), "secret_") {
				keysToDelete = append(keysToDelete, k)
			}
		}
		for i := range keysToDelete {
			delete(ed.RemoteParams, keysToDelete[i])
		}
	}

	return status
}

// UnredactedStatus returns a copy of the status currently loaded in memory, including secrets.
func (rw *remoteUnit) UnredactedStatus() *StatusFileData {
	rw.GetStatusLock().RLock()
	status := rw.GetStatusWithoutExtraData()
	ed, ok := rw.GetStatusCopy().ExtraData.(*RemoteExtraData)
	if ok {
		edCopy := *ed
		edCopy.RemoteParams = make(map[string]string)
		for k, v := range ed.RemoteParams {
			edCopy.RemoteParams[k] = v
		}
		status.ExtraData = &edCopy
	}
	rw.GetStatusLock().RUnlock()

	return status
}

// runAndMonitor waits for a connection to be available, then starts the remote unit and monitors it.
func (rw *remoteUnit) runAndMonitor(mw *utils.JobContext, forRelease bool, action actionFunc) error {
	return rw.getConnectionAndRun(mw, true, func(ctx context.Context, conn net.Conn, reader *bufio.Reader) error {
		err := action(ctx, conn, reader)
		if err != nil {
			mw.WorkerDone()

			return err
		}
		go func() {
			if forRelease {
				err := rw.BaseWorkUnitForWorkUnit.Release(false)
				if err != nil {
					rw.remoteLogger().Error("Error releasing unit %s: %s", rw.UnitDir(), err)
				}
			} else {
				rw.monitorRemoteUnit(ctx)
			}
			mw.WorkerDone()
		}()

		return nil
	}, func() {
		mw.WorkerDone()
	})
}

func (rw *remoteUnit) setExpiration(mw *utils.JobContext) {
	red := rw.Status().ExtraData.(*RemoteExtraData)
	dur := time.Until(red.Expiration)
	select {
	case <-mw.Done():
	case <-time.After(dur):
		red := rw.Status().ExtraData.(*RemoteExtraData)
		if !red.RemoteStarted {
			rw.UpdateFullStatus(func(status *StatusFileData) {
				status.Detail = fmt.Sprintf("Work unit expired on %s", red.Expiration.Format("Mon Jan 2 15:04:05"))
				status.State = WorkStateFailed
			})
			mw.Cancel()
		}
	}
}

// startOrRestart is a shared implementation of Start() and Restart().
func (rw *remoteUnit) startOrRestart(start bool) error {
	red := rw.Status().ExtraData.(*RemoteExtraData)
	if start && red.RemoteStarted {
		return fmt.Errorf("unit was already started")
	}
	newJobStarted := rw.topJC.NewJob(rw.GetWorkceptor().ctx, 1, true)
	if !newJobStarted {
		return fmt.Errorf("start or monitor process already running")
	}
	if start || !red.RemoteStarted {
		if !red.Expiration.IsZero() {
			go rw.setExpiration(rw.topJC)
		}

		return rw.runAndMonitor(rw.topJC, false, rw.StartRemoteUnit)
	} else if red.LocalReleased || red.LocalCancelled {
		return rw.runAndMonitor(rw.topJC, red.LocalReleased, func(ctx context.Context, conn net.Conn, reader *bufio.Reader) error {
			return rw.cancelOrReleaseRemoteUnit(ctx, conn, reader, red.LocalReleased)
		})
	}
	go func() {
		rw.monitorRemoteUnit(rw.topJC)
		rw.topJC.WorkerDone()
	}()

	return nil
}

// Start launches a job with given parameters.  If the remote node is unreachable, returns ErrPending
// and continues to retry in the background.
func (rw *remoteUnit) Start() error {
	return rw.startOrRestart(true)
}

// Restart resumes monitoring a job after a Receptor restart.
func (rw *remoteUnit) Restart() error {
	red := rw.Status().ExtraData.(*RemoteExtraData)
	if red.RemoteStarted {
		return rw.startOrRestart(false)
	}

	return fmt.Errorf("remote work had not previously started")
}

// cancelOrRelease is a shared implementation of Cancel() and Release().
func (rw *remoteUnit) cancelOrRelease(release bool, force bool) error {
	// Update the status file that the unit is locally cancelled/released
	var remoteStarted bool
	rw.UpdateFullStatus(func(status *StatusFileData) {
		status.ExtraData.(*RemoteExtraData).LocalCancelled = true
		if release {
			status.ExtraData.(*RemoteExtraData).LocalReleased = true
		}
		remoteStarted = status.ExtraData.(*RemoteExtraData).RemoteStarted
	})
	// if remote work has not started, don't attempt to connect to remote
	if !remoteStarted {
		rw.topJC.Cancel()
		rw.topJC.Wait()
		if release {
			return rw.BaseWorkUnitForWorkUnit.Release(true)
		}
		rw.UpdateBasicStatus(WorkStateFailed, "Locally Cancelled", 0)

		return nil
	}
	if release && force {
		err := rw.connectAndRun(rw.GetWorkceptor().ctx, func(ctx context.Context, conn net.Conn, reader *bufio.Reader) error {
			return rw.cancelOrReleaseRemoteUnit(ctx, conn, reader, true)
		})
		if err != nil {
			rw.remoteLogger().Error("Error with connect and run: %s", err)
		}

		return rw.BaseWorkUnitForWorkUnit.Release(true)
	}
	rw.topJC.NewJob(rw.GetWorkceptor().ctx, 1, false)

	return rw.runAndMonitor(rw.topJC, release, func(ctx context.Context, conn net.Conn, reader *bufio.Reader) error {
		return rw.cancelOrReleaseRemoteUnit(ctx, conn, reader, release)
	})
}

// Cancel stops a running job.
func (rw *remoteUnit) Cancel() error {
	return rw.cancelOrRelease(false, false)
}

// Release releases resources associated with a job.  Implies Cancel.
func (rw *remoteUnit) Release(force bool) error {
	return rw.cancelOrRelease(true, force)
}

func NewRemoteWorker(bwu BaseWorkUnitForWorkUnit, w *Workceptor, unitID, workType string) WorkUnit {
	return newRemoteWorker(bwu, w, unitID, workType)
}

func newRemoteWorker(bwu BaseWorkUnitForWorkUnit, w *Workceptor, unitID, workType string) WorkUnit {
	if bwu == nil {
		bwu = &BaseWorkUnit{}
	}
	rw := &remoteUnit{
		BaseWorkUnitForWorkUnit: bwu,
		logger:                  w.nc.GetLogger(),
	}
	rw.Init(w, unitID, workType, FileSystem{})
	red := &RemoteExtraData{}
	red.RemoteParams = make(map[string]string)
	rw.SetStatusExtraData(red)
	rw.topJC = &utils.JobContext{RunningLock: &sync.Mutex{}}

	return rw
}
