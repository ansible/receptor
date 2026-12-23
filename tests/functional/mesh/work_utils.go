package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ansible/receptor/pkg/workceptor"
	"github.com/ansible/receptor/tests/utils"
)

func workSetup(workPluginName workPlugin, t *testing.T) (map[string]*ReceptorControl, *LibMesh, []byte) {
	if workPluginName == "kube" {
		checkSkipKube(t)
	}

	m := workTestMesh(workPluginName)

	err := m.Start(t.Name())
	if err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel1()

	err = m.WaitForReady(ctx1)
	if err != nil {
		t.Fatal(err, m.DataDir)
	}

	nodes := m.GetNodes()
	controllers := make(map[string]*ReceptorControl)
	for k := range nodes {
		controller := NewReceptorControl()
		err = controller.Connect(nodes[k].GetControlSocket())
		if err != nil {
			t.Fatal(err, m.DataDir)
		}
		controllers[k] = controller
	}

	return controllers, m, []byte("1\n2\n3\n4\n5\n")
}

func assertFilesReleased(ctx context.Context, nodeDir, nodeID, unitID string) error {
	workPath := filepath.Join(nodeDir, "datadir", nodeID, unitID)
	check := func() bool {
		_, err := os.Stat(workPath)

		return os.IsNotExist(err)
	}
	if !utils.CheckUntilTimeout(ctx, 5*time.Second, check) {
		return fmt.Errorf("unitID %s on %s did not release", unitID, nodeID)
	}

	return nil
}

func assertStdoutFizeSize(ctx context.Context, dataDir, nodeID, unitID string, waitUntilSize int) error {
	stdoutFilename := filepath.Join(dataDir, nodeID, unitID, "stdout")
	check := func() bool {
		_, err := os.Stat(stdoutFilename)
		if os.IsNotExist(err) {
			return false
		}
		fstat, _ := os.Stat(stdoutFilename)

		return int(fstat.Size()) >= waitUntilSize
	}
	if !utils.CheckUntilTimeout(ctx, 3000*time.Millisecond, check) {
		return fmt.Errorf("file size not correct for %s", stdoutFilename)
	}

	return nil
}

func checkSkipKube(t *testing.T) {
	if skip := os.Getenv("SKIP_KUBE"); skip == "1" {
		t.Skip("Kubernetes tests are set to skip, unset SKIP_KUBE to run them")
	}
}

// getKubeConfigPath returns the kubeconfig path used by the tests:
// the KUBECONFIG environment variable if set, otherwise $HOME/.kube/config.
func getKubeConfigPath() string {
	if kubeconfig := os.Getenv("KUBECONFIG"); kubeconfig != "" {
		return kubeconfig
	}

	return filepath.Join(os.Getenv("HOME"), ".kube/config")
}

// submitRuntimeKubeWork brings up a single-node mesh whose kube worker
// accepts a runtime pod and kubeconfig, submits the pod manifest in podFile
// as a work unit of the given type, and returns the mesh (the caller is
// responsible for calling m.Destroy() and may use m.LogWriter), a connected
// controller, and the submitted unit ID.
func submitRuntimeKubeWork(ctx context.Context, t *testing.T, workType, podFile string) (LibMesh, *ReceptorControl, string) {
	checkSkipKube(t)

	m := NewLibMesh()
	node1 := m.NewLibNode("node1")
	node1.workerConfigs = []workceptor.WorkerConfig{
		workceptor.KubeWorkerCfg{
			WorkType:         workType,
			AuthMethod:       "runtime",
			Namespace:        "default",
			AllowRuntimePod:  true,
			AllowRuntimeAuth: true,
		},
	}

	if err := m.Start(t.Name()); err != nil {
		m.Destroy()
		t.Fatal(err, m.GetDataDir())
	}

	if err := m.WaitForReady(ctx); err != nil {
		m.Destroy()
		t.Fatal(err, m.GetDataDir())
	}

	nodes := m.GetNodes()
	controller := NewReceptorControl()
	if err := controller.Connect(nodes["node1"].GetControlSocket()); err != nil {
		m.Destroy()
		t.Fatal(err, m.GetDataDir())
	}

	submitJSON := new(bytes.Buffer)
	err := json.Compact(submitJSON, []byte(`{
		"command": "work",
		"subcommand": "submit",
		"node": "localhost",
		"worktype": "`+workType+`",
		"secret_kube_pod": "%s",
		"secret_kube_config": "%s"
    }`))
	if err != nil {
		m.Destroy()
		t.Fatal(err, m.GetDataDir())
	}

	kubeConfigBytes, err := os.ReadFile(getKubeConfigPath())
	if err != nil {
		m.Destroy()
		t.Fatal(err, m.GetDataDir())
	}

	podBytes, err := os.ReadFile(podFile)
	if err != nil {
		m.Destroy()
		t.Fatal(err, m.GetDataDir())
	}

	// The submit command is a JSON string, so embedded newlines in the pod
	// manifest and kubeconfig must be escaped.
	kubeConfig := strings.ReplaceAll(string(kubeConfigBytes), "\n", "\\n")
	pod := strings.ReplaceAll(string(podBytes), "\n", "\\n")
	command := fmt.Sprintf(submitJSON.String(), pod, kubeConfig)

	unitID, err := controller.WorkSubmitJSON(command)
	if err != nil {
		m.Destroy()
		t.Fatal(err, m.GetDataDir())
	}

	return m, controller, unitID
}
