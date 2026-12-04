package executor

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argofake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/mocks"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/tracing"
)

const (
	fakePodName       = "fake-test-pod-1234567890"
	fakeWorkflow      = "my-wf"
	fakeWorkflowUID   = "my-wf-uid"
	fakePodUID        = "my-pod-uid"
	fakeNodeID        = "my-node-id"
	fakeNamespace     = "default"
	fakeContainerName = "main"
)

func TestWorkflowExecutor_LoadArtifacts(t *testing.T) {
	tests := []struct {
		name     string
		artifact wfv1.Artifact
		error    string
	}{
		{"ErrNotSupplied", wfv1.Artifact{Name: "foo"}, "required artifact 'foo' not supplied"},
		{"ErrFailedToLoad", wfv1.Artifact{
			Name: "foo",
			Path: "/tmp/foo.txt",
			ArtifactLocation: wfv1.ArtifactLocation{
				S3: &wfv1.S3Artifact{
					Key: "my-key",
				},
			},
		}, "failed to load artifact 'foo': template artifact location not set"},
		{"ErrNoPath", wfv1.Artifact{
			Name: "foo",
			ArtifactLocation: wfv1.ArtifactLocation{
				S3: &wfv1.S3Artifact{
					S3Bucket: wfv1.S3Bucket{Endpoint: "my-endpoint", Bucket: "my-bucket"},
					Key:      "my-key",
				},
			},
		}, "Artifact 'foo' did not specify a path"},
		{"ErrDirTraversal", wfv1.Artifact{
			Name: "foo",
			Path: "/tmp/../etc/passwd",
			ArtifactLocation: wfv1.ArtifactLocation{
				S3: &wfv1.S3Artifact{
					S3Bucket: wfv1.S3Bucket{Endpoint: "my-endpoint", Bucket: "my-bucket"},
					Key:      "my-key",
				},
			},
		}, "Artifact 'foo' attempted to use a path containing '..'. Directory traversal is not permitted"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			tracing, err := tracing.New(ctx, `argoexec`) // TODO arguments here
			require.NoError(t, err)
			we := WorkflowExecutor{
				paths: PodPaths(),
				Process: &Process{
					Tracing: tracing,
				},
				Template: wfv1.Template{
					Inputs: wfv1.Inputs{
						Artifacts: []wfv1.Artifact{test.artifact},
					},
				},
			}
			err = we.loadArtifacts(ctx, "")
			require.EqualError(t, err, test.error)
		})
	}
}

func TestSaveParameters(t *testing.T) {
	fakeClientset := fake.NewClientset()
	mockRuntimeExecutor := mocks.ContainerRuntimeExecutor{}
	templateWithOutParam := wfv1.Template{
		Outputs: wfv1.Outputs{
			Parameters: []wfv1.Parameter{
				{
					Name: "my-out",
					ValueFrom: &wfv1.ValueFrom{
						Path: "/path",
					},
				},
			},
		},
	}
	we := WorkflowExecutor{
		paths:           PodPaths(),
		RuntimeExecutor: &mockRuntimeExecutor,
		Process: &Process{
			PodName:   fakePodName,
			ClientSet: fakeClientset,
			Namespace: fakeNamespace,
		},
		Template: templateWithOutParam,
	}
	mockRuntimeExecutor.On("GetFileContents", fakeContainerName, "/path").Return("has a newline\n", nil)

	ctx := logging.TestContext(t.Context())
	err := we.SaveParameters(ctx)
	require.NoError(t, err)
	assert.Equal(t, "has a newline", we.capturedOutputs().Parameters[0].Value.String())
	// Capture writes to the task's outputs copy, never to the template.
	assert.Nil(t, we.Template.Outputs.Parameters[0].Value)
}

// TestIsBaseImagePath tests logic of isBaseImagePath which determines if a path is coming from a
// base image layer versus a shared volumeMount.
func TestIsBaseImagePath(t *testing.T) {
	templateWithSameDir := wfv1.Template{
		Inputs: wfv1.Inputs{
			Artifacts: []wfv1.Artifact{
				{
					Name: "samedir",
					Path: "/samedir",
				},
			},
		},
		Container: &corev1.Container{},
		Outputs: wfv1.Outputs{
			Artifacts: []wfv1.Artifact{
				{
					Name: "samedir",
					Path: "/samedir",
				},
			},
		},
	}

	we := WorkflowExecutor{
		paths:    PodPaths(),
		Process:  &Process{},
		Template: templateWithSameDir,
	}
	// 1. unrelated dir/file should be captured from base image layer
	assert.True(t, we.isBaseImagePath("/foo"))

	// 2. when input and output directory is same, it should be captured from shared emptyDir
	assert.False(t, we.isBaseImagePath("/samedir"))

	// 3. when output is a sub path of input dir, it should be captured from shared emptyDir
	we.Template.Outputs.Artifacts[0].Path = "/samedir/inner"
	assert.False(t, we.isBaseImagePath("/samedir/inner"))

	// 4. when output happens to overlap with input (in name only), it should be captured from base image layer
	we.Template.Inputs.Artifacts[0].Path = "/hello.txt"
	we.Template.Outputs.Artifacts[0].Path = "/hello.txt-COINCIDENCE"
	assert.True(t, we.isBaseImagePath("/hello.txt-COINCIDENCE"))

	// 5. when output is under a user specified volumeMount, it should be captured from shared mount
	we.Template.Inputs.Artifacts = nil
	we.Template.Container.VolumeMounts = []corev1.VolumeMount{
		{
			Name:      "workdir",
			MountPath: "/user-mount",
		},
	}
	we.Template.Outputs.Artifacts[0].Path = "/user-mount/some-path"
	assert.False(t, we.isBaseImagePath("/user-mount"))
	assert.False(t, we.isBaseImagePath("/user-mount/some-path"))
	assert.False(t, we.isBaseImagePath("/user-mount/some-path/foo"))
	assert.True(t, we.isBaseImagePath("/user-mount-coincidence"))
}

// TestIsBaseImagePathInitless covers the init-less divergence in isBaseImagePath:
// when an output path overlaps an input artifact path, init-less mode must treat
// it as a base image path so the output is read from the emissary-staged live
// file rather than the shared input emptyDir (which would silently upload the
// stale input when the user replaces the file via rm+recreate or rename). Legacy
// mode keeps reading the shared mount, where the SubPath bind mount stays current.
func TestIsBaseImagePathInitless(t *testing.T) {
	newWe := func() *WorkflowExecutor {
		return &WorkflowExecutor{
			paths:   PodPaths(),
			Process: &Process{},
			Template: wfv1.Template{
				Container: &corev1.Container{},
				Inputs: wfv1.Inputs{
					Artifacts: []wfv1.Artifact{{Name: "samedir", Path: "/samedir"}},
				},
				Outputs: wfv1.Outputs{
					Artifacts: []wfv1.Artifact{{Name: "samedir", Path: "/samedir"}},
				},
			},
		}
	}

	t.Run("legacy mode reads the shared input mount", func(t *testing.T) {
		we := newWe()
		// Exact overlap and sub-path overlap both come from the shared emptyDir.
		assert.False(t, we.isBaseImagePath("/samedir"))
		we.Template.Outputs.Artifacts[0].Path = "/samedir/inner"
		assert.False(t, we.isBaseImagePath("/samedir/inner"))
	})

	t.Run("init-less mode reads the live emissary-staged output", func(t *testing.T) {
		we := newWe()
		we.layout = LayoutInitless
		assert.True(t, we.isBaseImagePath("/samedir"))
		we.Template.Outputs.Artifacts[0].Path = "/samedir/inner"
		assert.True(t, we.isBaseImagePath("/samedir/inner"))
	})

	t.Run("init-less mode still reads user volumes from the mirror", func(t *testing.T) {
		we := newWe()
		we.layout = LayoutInitless
		// A user-declared volume overlap is delivered into the real (shared) volume
		// and the emissary intentionally skips staging it, so it must keep reading
		// the mirror even in init-less mode.
		we.Template.Inputs.Artifacts = nil
		we.Template.Container.VolumeMounts = []corev1.VolumeMount{{Name: "workdir", MountPath: "/user-mount"}}
		we.Template.Outputs.Artifacts[0].Path = "/user-mount/some-path"
		assert.False(t, we.isBaseImagePath("/user-mount/some-path"))
	})
}

// TestStageArchiveFileInitlessOverlap proves the read-side fix end to end: with
// an input artifact and an output artifact sharing a path, init-less staging
// fetches the live output through the runtime executor (the emissary already
// tarred main's current file), while legacy staging reads the mirrored mount and
// never touches the live-output path.
func TestStageArchiveFileInitlessOverlap(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tr, err := tracing.New(ctx, "argoexec")
	require.NoError(t, err)

	newWe := func(rt *mocks.ContainerRuntimeExecutor) *WorkflowExecutor {
		return &WorkflowExecutor{
			paths:           PodPaths(),
			RuntimeExecutor: rt,
			Process: &Process{
				Tracing: tr,
			},
			Template: wfv1.Template{
				Inputs:  wfv1.Inputs{Artifacts: []wfv1.Artifact{{Name: "samedir", Path: "/samedir"}}},
				Outputs: wfv1.Outputs{Artifacts: []wfv1.Artifact{{Name: "samedir", Path: "/samedir"}}},
			},
		}
	}

	t.Run("init-less fetches the live output via the runtime executor", func(t *testing.T) {
		rt := &mocks.ContainerRuntimeExecutor{}
		// CopyFile is the live-output path: the emissary inside main has already
		// staged the current (possibly rm+recreated) file. Reading the input
		// emptyDir instead would skip CopyFile and upload the stale input.
		rt.On("CopyFile", mock.Anything, common.MainContainerName, "/samedir", mock.Anything, mock.Anything).Return(nil)
		we := newWe(rt)
		we.layout = LayoutInitless
		art := we.Template.Outputs.Artifacts[0]
		fileName, localArtPath, err := we.stageArchiveFile(ctx, common.MainContainerName, &art)
		require.NoError(t, err)
		assert.Equal(t, "samedir.tgz", fileName)
		assert.NotEmpty(t, localArtPath)
		rt.AssertCalled(t, "CopyFile", mock.Anything, common.MainContainerName, "/samedir", mock.Anything, mock.Anything)
	})

	t.Run("legacy reads the mirrored mount, never the live-output path", func(t *testing.T) {
		rt := &mocks.ContainerRuntimeExecutor{}
		we := newWe(rt)
		art := we.Template.Outputs.Artifacts[0]
		// Legacy staging reads /mainctrfs/samedir directly. There is no such file in
		// this unit test so staging fails, but the point is that the live-output
		// path (CopyFile) is never used in legacy mode.
		_, _, _ = we.stageArchiveFile(ctx, common.MainContainerName, &art)
		rt.AssertNotCalled(t, "CopyFile")
	})
}

func TestDefaultParameters(t *testing.T) {
	fakeClientset := fake.NewClientset()
	mockRuntimeExecutor := mocks.ContainerRuntimeExecutor{}
	templateWithOutParam := wfv1.Template{
		Outputs: wfv1.Outputs{
			Parameters: []wfv1.Parameter{
				{
					Name: "my-out",
					ValueFrom: &wfv1.ValueFrom{
						Default: wfv1.AnyStringPtr("Default Value"),
						Path:    "/path",
					},
				},
			},
		},
	}
	we := WorkflowExecutor{
		paths:           PodPaths(),
		RuntimeExecutor: &mockRuntimeExecutor,
		Process: &Process{
			PodName:   fakePodName,
			ClientSet: fakeClientset,
			Namespace: fakeNamespace,
		},
		Template: templateWithOutParam,
	}
	mockRuntimeExecutor.On("GetFileContents", fakeContainerName, "/path").Return("", fmt.Errorf("file not found"))

	ctx := logging.TestContext(t.Context())
	err := we.SaveParameters(ctx)
	require.NoError(t, err)
	assert.Equal(t, "Default Value", we.capturedOutputs().Parameters[0].Value.String())
}

func TestDefaultParametersEmptyString(t *testing.T) {
	fakeClientset := fake.NewClientset()
	mockRuntimeExecutor := mocks.ContainerRuntimeExecutor{}
	templateWithOutParam := wfv1.Template{
		Outputs: wfv1.Outputs{
			Parameters: []wfv1.Parameter{
				{
					Name: "my-out",
					ValueFrom: &wfv1.ValueFrom{
						Default: wfv1.AnyStringPtr(""),
						Path:    "/path",
					},
				},
			},
		},
	}
	we := WorkflowExecutor{
		paths:           PodPaths(),
		RuntimeExecutor: &mockRuntimeExecutor,
		Process: &Process{
			PodName:   fakePodName,
			ClientSet: fakeClientset,
			Namespace: fakeNamespace,
		},
		Template: templateWithOutParam,
	}
	mockRuntimeExecutor.On("GetFileContents", fakeContainerName, "/path").Return("", fmt.Errorf("file not found"))

	ctx := logging.TestContext(t.Context())
	err := we.SaveParameters(ctx)
	require.NoError(t, err)
	assert.Empty(t, we.capturedOutputs().Parameters[0].Value.String())
}

func TestIsTarball(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tests := []struct {
		path      string
		isTarball bool
		expectErr bool
	}{
		{"testdata/file", false, false},
		{"testdata/file.zip", false, false},
		{"testdata/file.tar", false, false},
		{"testdata/file.gz", false, false},
		{"testdata/file.tar.gz", true, false},
		{"testdata/file.tgz", true, false},
		{"testdata/not-found", false, true},
	}

	for _, test := range tests {
		ok, err := isTarball(ctx, test.path)
		if test.expectErr {
			require.Error(t, err, test.path)
		} else {
			require.NoError(t, err, test.path)
		}
		assert.Equal(t, test.isTarball, ok, test.path)
	}
}

func TestUnzip(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	zipPath := "testdata/file.zip"
	destPath := "testdata/unzippedFile"

	// test
	err := unzip(ctx, zipPath, destPath)
	require.NoError(t, err)

	// check unzipped file
	fileInfo, err := os.Stat(destPath)
	require.NoError(t, err)
	assert.True(t, fileInfo.Mode().IsRegular())

	// cleanup
	err = os.Remove(destPath)
	require.NoError(t, err)
}

func TestUntar(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tarPath := "testdata/file.tar.gz"
	destPath := "testdata/untarredDir"
	filePath := "testdata/untarredDir/file"
	linkPath := "testdata/untarredDir/link"
	emptyDirPath := "testdata/untarredDir/empty-dir"

	// test
	err := untar(ctx, tarPath, destPath)
	require.NoError(t, err)

	// check untarred contents
	fileInfo, err := os.Stat(destPath)
	require.NoError(t, err)
	assert.True(t, fileInfo.Mode().IsDir())
	fileInfo, err = os.Stat(filePath)
	require.NoError(t, err)
	assert.True(t, fileInfo.Mode().IsRegular())
	dirInfo, err := os.Stat(destPath)
	require.NoError(t, err)
	// check that the modification time of the file is retained
	assert.True(t, fileInfo.ModTime().Before(dirInfo.ModTime()))
	fileInfo, err = os.Stat(linkPath)
	require.NoError(t, err)
	assert.True(t, fileInfo.Mode().IsRegular())
	fileInfo, err = os.Stat(emptyDirPath)
	require.NoError(t, err)
	assert.True(t, fileInfo.Mode().IsDir())

	// cleanup
	err = os.Remove(linkPath)
	require.NoError(t, err)
	err = os.Remove(filePath)
	require.NoError(t, err)
	err = os.Remove(emptyDirPath)
	require.NoError(t, err)
	err = os.Remove(destPath)
	require.NoError(t, err)
}

func buildTarGz(t *testing.T, path string, entries []struct {
	header  tar.Header
	content string
},
) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		h := e.header
		if e.content != "" {
			h.Size = int64(len(e.content))
		}
		require.NoError(t, tw.WriteHeader(&h))
		if e.content != "" {
			_, err := tw.Write([]byte(e.content))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gw.Close())
}

func TestUntarRootDirEntryIsNoOp(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	// rootDirEntryNames are the spellings tar writers use for the archive root:
	// GNU/BSD `tar -C <dir> .` writes "./", Python's tarfile.add(".") writes ".".
	var rootDirEntryNames = []string{"./", "."}

	for _, rootName := range rootDirEntryNames {
		t.Run(rootName, func(t *testing.T) {
			tmpDir := t.TempDir()
			tarPath := filepath.Join(tmpDir, "dataset.tar.gz")
			destDir := filepath.Join(tmpDir, "dest")

			buildTarGz(t, tarPath, []struct {
				header  tar.Header
				content string
			}{
				{header: tar.Header{Name: rootName, Typeflag: tar.TypeDir, Mode: 0o755}},
				{header: tar.Header{Name: "./file.txt", Typeflag: tar.TypeReg, Mode: 0o644}, content: "hello"},
				{header: tar.Header{Name: "./subdir/", Typeflag: tar.TypeDir, Mode: 0o755}},
				{header: tar.Header{Name: "./subdir/nested.txt", Typeflag: tar.TypeReg, Mode: 0o644}, content: "nested"},
			})

			err := untar(ctx, tarPath, destDir)
			require.NoError(t, err)

			// The root entry must not add anything: dest holds exactly the archive's children.
			entries, err := os.ReadDir(destDir)
			require.NoError(t, err)
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			assert.Equal(t, []string{"file.txt", "subdir"}, names)

			content, err := os.ReadFile(filepath.Join(destDir, "file.txt"))
			require.NoError(t, err)
			assert.Equal(t, "hello", string(content))

			content, err = os.ReadFile(filepath.Join(destDir, "subdir", "nested.txt"))
			require.NoError(t, err)
			assert.Equal(t, "nested", string(content))
		})
	}
}

// A `tar -C <dir> .` archive of a directory holding a single file goes through
// unpack()'s single-entry branch, which renames that entry to destPath. This
// pins the existing behaviour: dest becomes the file, not a directory holding it.
func TestUntarRootDirEntrySingleChild(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	// rootDirEntryNames are the spellings tar writers use for the archive root:
	// GNU/BSD `tar -C <dir> .` writes "./", Python's tarfile.add(".") writes ".".
	var rootDirEntryNames = []string{"./", "."}

	for _, rootName := range rootDirEntryNames {
		t.Run(rootName, func(t *testing.T) {
			tmpDir := t.TempDir()
			tarPath := filepath.Join(tmpDir, "dataset.tar.gz")
			destDir := filepath.Join(tmpDir, "dest")

			buildTarGz(t, tarPath, []struct {
				header  tar.Header
				content string
			}{
				{header: tar.Header{Name: rootName, Typeflag: tar.TypeDir, Mode: 0o755}},
				{header: tar.Header{Name: "./file.txt", Typeflag: tar.TypeReg, Mode: 0o644}, content: "hello"},
			})

			err := untar(ctx, tarPath, destDir)
			require.NoError(t, err)

			fi, err := os.Stat(destDir)
			require.NoError(t, err)
			assert.True(t, fi.Mode().IsRegular(), "dest should be the single extracted file")

			content, err := os.ReadFile(destDir)
			require.NoError(t, err)
			assert.Equal(t, "hello", string(content))
		})
	}
}

func TestUntarRootEntryNonDirRejected(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	tests := []struct {
		name    string
		header  tar.Header
		content string // tar disallows body data on non-regular entries (e.g. symlinks)
		wantErr string
	}{
		{
			name:    "regular file at root",
			header:  tar.Header{Name: ".", Typeflag: tar.TypeReg, Mode: 0o644},
			content: "pwned",
			wantErr: "illegal file path: .",
		},
		{
			name:    "symlink at root",
			header:  tar.Header{Name: ".", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0o777},
			wantErr: "illegal file path: .",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			tarPath := filepath.Join(tmpDir, "malicious.tar.gz")
			destDir := filepath.Join(tmpDir, "dest")

			buildTarGz(t, tarPath, []struct {
				header  tar.Header
				content string
			}{
				{header: tt.header, content: tt.content},
			})

			err := untar(ctx, tarPath, destDir)
			// Exact match: later checks in untar also reject these entries, with a
			// different message, so a substring match would not catch a regression here.
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

// buildZip writes a zip archive holding entries in order. A name ending in "/"
// is a directory entry; any other name is a file holding content.
func buildZip(t *testing.T, path string, entries []struct {
	name    string
	content string
},
) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	zw := zip.NewWriter(f)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Store}
		if strings.HasSuffix(e.name, "/") {
			h.SetMode(os.ModeDir | 0o755)
		} else {
			h.SetMode(0o644)
		}
		w, err := zw.CreateHeader(h)
		require.NoError(t, err)
		if e.content != "" {
			_, err = w.Write([]byte(e.content))
			require.NoError(t, err)
		}
	}
	require.NoError(t, zw.Close())
}

func TestUnzipRootDirEntryIsNoOp(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	// Directory entries that resolve to the archive root. Go's archive/zip and
	// other writers can emit "./".
	for _, rootName := range []string{"./", "a/../"} {
		t.Run(rootName, func(t *testing.T) {
			tmpDir := t.TempDir()
			zipPath := filepath.Join(tmpDir, "dataset.zip")
			destDir := filepath.Join(tmpDir, "dest")

			buildZip(t, zipPath, []struct {
				name    string
				content string
			}{
				{name: rootName},
				{name: "./file.txt", content: "hello"},
				{name: "./subdir/"},
				{name: "./subdir/nested.txt", content: "nested"},
			})

			require.NoError(t, unzip(ctx, zipPath, destDir))

			// The root entry must not add anything: dest holds exactly the archive's children.
			entries, err := os.ReadDir(destDir)
			require.NoError(t, err)
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			assert.Equal(t, []string{"file.txt", "subdir"}, names)

			content, err := os.ReadFile(filepath.Join(destDir, "file.txt"))
			require.NoError(t, err)
			assert.Equal(t, "hello", string(content))

			content, err = os.ReadFile(filepath.Join(destDir, "subdir", "nested.txt"))
			require.NoError(t, err)
			assert.Equal(t, "nested", string(content))
		})
	}
}

func TestUnzipRootOrTraversalEntryRejected(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	// A file entry that resolves to the destination itself, and "../"
	// traversal, are still rejected.
	for _, name := range []string{".", "a/..", "../pwned", "a/../../pwned"} {
		t.Run(name, func(t *testing.T) {
			tmpDir := t.TempDir()
			zipPath := filepath.Join(tmpDir, "malicious.zip")
			destDir := filepath.Join(tmpDir, "dest")

			buildZip(t, zipPath, []struct {
				name    string
				content string
			}{
				{name: name, content: "pwned"},
			})

			err := unzip(ctx, zipPath, destDir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "Illegal file path")
			assert.NoFileExists(t, filepath.Join(tmpDir, "pwned"))
		})
	}
}

func TestUntarPathTraversalRejected(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tmpDir := t.TempDir()
	tarPath := filepath.Join(tmpDir, "malicious.tar.gz")
	destDir := filepath.Join(tmpDir, "dest")
	require.NoError(t, os.MkdirAll(destDir, 0o755))

	buildTarGz(t, tarPath, []struct {
		header  tar.Header
		content string
	}{
		{header: tar.Header{Name: "../../../../etc/pwned", Typeflag: tar.TypeReg, Mode: 0o644}, content: "pwned"},
	})

	err := untar(ctx, tarPath, destDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "illegal file path")
}

func TestChmod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not work in windows")
	}

	type perm struct {
		dir  string
		file string
	}

	tests := []struct {
		mode        int32
		recurse     bool
		permissions perm
	}{
		{
			0o777,
			false,
			perm{
				"drwxrwxrwx",
				"-rw-------",
			},
		},
		{
			0o777,
			true,
			perm{
				"drwxrwxrwx",
				"-rwxrwxrwx",
			},
		},
	}

	for _, test := range tests {
		// Setup directory and file for testing
		tempDir := t.TempDir()

		tempFile, err := os.CreateTemp(tempDir, "chmod-file-test")
		require.NoError(t, err)

		// Run chmod function
		err = chmod(tempDir, test.mode, test.recurse)
		require.NoError(t, err)

		// Check directory mode if set
		dirPermission, err := os.Stat(tempDir)
		require.NoError(t, err)
		assert.Equal(t, dirPermission.Mode().String(), test.permissions.dir)

		// Check file mode mode if set
		filePermission, err := os.Stat(tempFile.Name())
		require.NoError(t, err)
		assert.Equal(t, filePermission.Mode().String(), test.permissions.file)
	}
}

func TestSaveArtifacts(t *testing.T) {
	fakeClientset := fake.NewClientset()
	mockRuntimeExecutor := mocks.ContainerRuntimeExecutor{}
	mockTaskResultClient := argofake.NewClientset().ArgoprojV1alpha1().WorkflowTaskResults(fakeNamespace)
	templateWithOutParam := wfv1.Template{
		Inputs: wfv1.Inputs{
			Artifacts: []wfv1.Artifact{
				{
					Name: "samedir",
					Path: string(os.PathSeparator) + "samedir",
				},
			},
		},
		Outputs: wfv1.Outputs{
			Artifacts: []wfv1.Artifact{
				{
					Name:     "samedir",
					Path:     string(os.PathSeparator) + "samedir",
					Optional: true,
				},
			},
		},
	}
	templateOptionFalse := wfv1.Template{
		Inputs: wfv1.Inputs{
			Artifacts: []wfv1.Artifact{
				{
					Name: "samedir",
					Path: string(os.PathSeparator) + "samedir",
				},
			},
		},
		Outputs: wfv1.Outputs{
			Artifacts: []wfv1.Artifact{
				{
					Name:     "samedir",
					Path:     string(os.PathSeparator) + "samedir",
					Optional: false,
				},
			},
		},
	}
	templateZipArchive := wfv1.Template{
		Inputs: wfv1.Inputs{
			Artifacts: []wfv1.Artifact{
				{
					Name: "samedir",
					Path: string(os.PathSeparator) + "samedir",
				},
			},
		},
		Outputs: wfv1.Outputs{
			Artifacts: []wfv1.Artifact{
				{
					Name:     "samedir",
					Path:     string(os.PathSeparator) + "samedir",
					Optional: true,
					Archive: &wfv1.ArchiveStrategy{
						Zip: &wfv1.ZipStrategy{},
					},
				},
			},
		},
	}
	ctx := logging.TestContext(t.Context())
	tracing, err := tracing.New(ctx, `argoexec`) // TODO arguments here
	require.NoError(t, err)
	tests := []struct {
		workflowExecutor *WorkflowExecutor
		expectError      bool
	}{
		{
			workflowExecutor: &WorkflowExecutor{
				paths:           PodPaths(),
				RuntimeExecutor: &mockRuntimeExecutor,
				Process: &Process{
					PodName:          fakePodName,
					ClientSet:        fakeClientset,
					Namespace:        fakeNamespace,
					taskResultClient: mockTaskResultClient,
					Tracing:          tracing,
				},
				Template: templateWithOutParam,
			},
			expectError: false,
		},
		{
			workflowExecutor: &WorkflowExecutor{
				paths:           PodPaths(),
				RuntimeExecutor: &mockRuntimeExecutor,
				Process: &Process{
					PodName:          fakePodName,
					ClientSet:        fakeClientset,
					Namespace:        fakeNamespace,
					taskResultClient: mockTaskResultClient,
					Tracing:          tracing,
				},
				Template: templateOptionFalse,
			},
			expectError: true,
		},
		{
			workflowExecutor: &WorkflowExecutor{
				paths:           PodPaths(),
				RuntimeExecutor: &mockRuntimeExecutor,
				Process: &Process{
					PodName:          fakePodName,
					ClientSet:        fakeClientset,
					Namespace:        fakeNamespace,
					taskResultClient: mockTaskResultClient,
					Tracing:          tracing,
				},
				Template: templateZipArchive,
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		ctx := logging.TestContext(t.Context())
		_, err := tt.workflowExecutor.SaveArtifacts(ctx)
		if err != nil {
			assert.True(t, tt.expectError)
			continue
		}
		assert.False(t, tt.expectError)
	}
}

func TestMonitorProgress(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	annotationPackTickDuration := 5 * time.Millisecond
	readProgressFileTickDuration := time.Millisecond
	progressFile := "/tmp/progress"

	wfFake := argofake.NewClientset(&wfv1.WorkflowTaskSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: fakeNamespace,
			Name:      fakeWorkflow,
		},
	})
	taskResults := wfFake.ArgoprojV1alpha1().WorkflowTaskResults(fakeNamespace)
	process, err := NewProcess(
		ctx,
		nil,
		taskResults,
		nil,
		func(TaskPaths) ContainerRuntimeExecutor { return &mocks.ContainerRuntimeExecutor{} },
		ProcessConfig{
			PodName:                fakePodName,
			PodUID:                 fakePodUID,
			Namespace:              fakeNamespace,
			TaskResultRetryTimeout: 90 * time.Second,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, process.taskResultRetryTimeout)
	assert.Equal(t, defaultTaskResultBackoff, process.taskResultBackoff)
	cfg := TaskConfig{
		WorkflowName:              fakeWorkflow,
		WorkflowUID:               fakeWorkflowUID,
		NodeID:                    fakeNodeID,
		Template:                  wfv1.Template{},
		IncludeScriptOutput:       false,
		Deadline:                  time.Now(),
		ProgressPatchTickDuration: annotationPackTickDuration,
		ProgressFileTickDuration:  readProgressFileTickDuration,
	}
	we := process.NewExecutor(Task{Config: cfg, Paths: PodPaths()}, LayoutLegacy, process.NewTaskResultSink(cfg))

	go we.monitorProgress(ctx, progressFile)

	err = os.WriteFile(progressFile, []byte("100/100\n"), os.ModePerm)
	require.NoError(t, err)

	time.Sleep(time.Second)

	result, err := taskResults.Get(ctx, fakeNodeID, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, fakeWorkflow, result.Labels[common.LabelKeyWorkflow])
	assert.Len(t, result.OwnerReferences, 1)
	assert.Equal(t, wfv1.Progress("100/100"), result.Progress)
}

func TestSaveLogs(t *testing.T) {
	const artStorageError = "artifact storage is not configured; see the docs for setup instructions: https://argo-workflows.readthedocs.io/en/latest/configure-artifact-repository/"
	mockRuntimeExecutor := mocks.ContainerRuntimeExecutor{}
	mockRuntimeExecutor.On("GetOutputStream", mock.Anything, mock.AnythingOfType("string"), true).Return(io.NopCloser(strings.NewReader("hello world")), nil)
	t.Run("Simple Pod node", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		tracing, err := tracing.New(ctx, `argoexec`)
		require.NoError(t, err)
		templateWithArchiveLogs := wfv1.Template{
			ArchiveLocation: &wfv1.ArtifactLocation{
				ArchiveLogs: new(true),
			},
		}
		we := WorkflowExecutor{
			paths:           PodPaths(),
			RuntimeExecutor: &mockRuntimeExecutor,
			Process: &Process{
				Tracing: tracing,
			},
			Template: templateWithArchiveLogs,
		}

		logArtifacts := we.SaveLogs(ctx)

		require.EqualError(t, we.errors[0], artStorageError)
		assert.Empty(t, logArtifacts)
	})

	t.Run("container with no log file is skipped, not an error", func(t *testing.T) {
		// A container killed before its command ran (e.g. a containerSet member
		// whose dependency failed, then SIGTERM'd) has no combined log. SaveLogs
		// must skip it, not record an error — otherwise the init-less supervisor
		// crash-loops and the pod never completes.
		ctx := logging.TestContext(t.Context())
		tr, err := tracing.New(ctx, `argoexec`)
		require.NoError(t, err)
		rt := &mocks.ContainerRuntimeExecutor{}
		rt.On("GetOutputStream", mock.Anything, mock.AnythingOfType("string"), true).
			Return((io.ReadCloser)(nil), os.ErrNotExist)
		we := WorkflowExecutor{
			paths:           PodPaths(),
			RuntimeExecutor: rt,
			Process: &Process{
				Tracing: tr,
			},
			Template: wfv1.Template{ArchiveLocation: &wfv1.ArtifactLocation{ArchiveLogs: new(true)}},
		}

		logArtifacts := we.SaveLogs(ctx)

		assert.Empty(t, logArtifacts)
		assert.NoError(t, we.HasError(), "a missing combined log must not be a fatal error")
	})
}

func TestReportOutputs(t *testing.T) {
	mockRuntimeExecutor := mocks.ContainerRuntimeExecutor{}
	mockTaskResultClient := argofake.NewClientset().ArgoprojV1alpha1().WorkflowTaskResults(fakeNamespace)
	t.Run("Simple report output", func(t *testing.T) {
		artifacts := []wfv1.Artifact{
			{
				Name: "samedir",
				Path: "/samedir",
			},
		}
		templateWithArtifacts := wfv1.Template{
			Inputs: wfv1.Inputs{
				Artifacts: artifacts,
			},
		}
		ctx := logging.TestContext(t.Context())
		tracing, err := tracing.New(ctx, `argoexec`) // TODO arguments here
		require.NoError(t, err)
		we := WorkflowExecutor{
			paths:           PodPaths(),
			RuntimeExecutor: &mockRuntimeExecutor,
			Process: &Process{
				taskResultClient:       mockTaskResultClient,
				Tracing:                tracing,
				taskResultRetryTimeout: time.Minute,
				taskResultBackoff:      defaultTaskResultBackoff,
			},
			Template: templateWithArtifacts,
		}
		we.sink = we.NewTaskResultSink(TaskConfig{})

		err = we.ReportOutputs(ctx, artifacts, true)

		require.NoError(t, err)
		assert.Empty(t, we.errors)
	})
}

// newFlakyTaskResultExecutor returns an executor whose task result API
// fails with a transient error until outage has passed (forever if
// outage is negative). Retries are scaled down to milliseconds: the
// backoff reaches its cap after 15ms.
func newFlakyTaskResultExecutor(t *testing.T, outage, retryTimeout time.Duration) (*WorkflowExecutor, *argofake.Clientset) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	tr, err := tracing.New(ctx, `argoexec`)
	require.NoError(t, err)
	clientset := argofake.NewClientset()
	start := time.Now()
	clientset.PrependReactor("*", "workflowtaskresults", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		if outage < 0 || time.Since(start) < outage {
			return true, nil, apierr.NewServiceUnavailable("API server unavailable")
		}
		return false, nil, nil
	})
	we := &WorkflowExecutor{
		Process: &Process{
			taskResultClient:          clientset.ArgoprojV1alpha1().WorkflowTaskResults(fakeNamespace),
			Tracing:                   tr,
			taskResultRetryTimeout:    retryTimeout,
			interimResultRetryTimeout: retryTimeout,
			taskResultBackoff:         wait.Backoff{Duration: time.Millisecond, Factor: 2, Steps: math.MaxInt32, Cap: 10 * time.Millisecond},
		},
		workflow: fakeWorkflow,
		nodeID:   fakeNodeID,
	}
	we.sink = we.NewTaskResultSink(TaskConfig{WorkflowName: fakeWorkflow, NodeID: fakeNodeID})
	return we, clientset
}

func TestDefaultTaskResultBackoff(t *testing.T) {
	backoff := defaultTaskResultBackoff
	backoff.Jitter = 0
	delay := backoff.DelayFunc()
	var delays []time.Duration
	for range 8 {
		delays = append(delays, delay())
	}
	s := time.Second
	assert.Equal(t, []time.Duration{1 * s, 2 * s, 4 * s, 8 * s, 16 * s, 30 * s, 30 * s, 30 * s}, delays)
}

func TestTaskResultRetries(t *testing.T) {
	t.Run("OutageLongerThanTimeoutFails", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		we, _ := newFlakyTaskResultExecutor(t, -1, 100*time.Millisecond)

		start := time.Now()
		err := we.sink.Send(ctx, wfv1.NodeResult{Progress: "1/2"})
		require.Error(t, err)
		assert.True(t, apierr.IsServiceUnavailable(err), "returns the last API error, got %v", err)
		require.ErrorContains(t, err, "gave up writing task result after 100ms: ")
		assert.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)

		we.InitializeOutput(ctx)
		we.FinalizeOutput(ctx)
		assert.Len(t, we.errors, 2)
	})
	t.Run("InterimWritesUseTheirOwnLimit", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		we, _ := newFlakyTaskResultExecutor(t, -1, time.Minute)
		we.sink.(*taskResultSink).interimRetryTimeout = 50 * time.Millisecond

		start := time.Now()
		we.InitializeOutput(ctx)
		assert.Less(t, time.Since(start), 10*time.Second)
		require.Len(t, we.errors, 1)
		assert.True(t, apierr.IsServiceUnavailable(we.errors[0]), "got %v", we.errors[0])

		start = time.Now()
		err := we.sink.Progress(ctx, "1/2")
		assert.Less(t, time.Since(start), 10*time.Second)
		require.ErrorContains(t, err, "gave up writing task result after 50ms: ")
	})
	t.Run("OutagePastBackoffCapButShorterThanTimeoutSucceeds", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		we, clientset := newFlakyTaskResultExecutor(t, 200*time.Millisecond, time.Minute)

		require.NoError(t, we.sink.Send(ctx, wfv1.NodeResult{Progress: "1/2"}))
		result, err := clientset.ArgoprojV1alpha1().WorkflowTaskResults(fakeNamespace).Get(ctx, fakeNodeID, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, wfv1.Progress("1/2"), result.Progress)
	})
	t.Run("CancelStopsRetrying", func(t *testing.T) {
		ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
		we, _ := newFlakyTaskResultExecutor(t, -1, time.Minute)
		time.AfterFunc(50*time.Millisecond, cancel)

		start := time.Now()
		err := we.sink.Send(ctx, wfv1.NodeResult{Progress: "1/2"})
		assert.Less(t, time.Since(start), 10*time.Second)
		assert.True(t, apierr.IsServiceUnavailable(err), "returns the last API error, got %v", err)
		assert.NotContains(t, err.Error(), "gave up", "the limit didn't run out")
	})
	t.Run("AttemptInFlightIsCutOff", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		we, _ := newFlakyTaskResultExecutor(t, 0, 50*time.Millisecond)

		start := time.Now()
		err := we.sink.(*taskResultSink).retry(ctx, 50*time.Millisecond, func(ctx context.Context) error {
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
			return apierr.NewForbidden(wfv1.Resource("workflowtaskresults"), fakeNodeID, ctx.Err())
		})
		elapsed := time.Since(start)
		assert.GreaterOrEqual(t, elapsed, 50*time.Millisecond)
		assert.Less(t, elapsed, 10*time.Second)
		require.EqualError(t, err, "gave up writing task result after 50ms: context deadline exceeded")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
	t.Run("AttemptInFlightIsCutOffAfterTransientError", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		// The second attempt has to start before the limit runs out. A slow
		// runner (Windows timers tick every ~15ms) can take well over 50ms
		// to get there, so allow a second.
		we, _ := newFlakyTaskResultExecutor(t, 0, time.Second)

		attempts := 0
		err := we.sink.(*taskResultSink).retry(ctx, time.Second, func(ctx context.Context) error {
			attempts++
			if attempts == 1 {
				return apierr.NewServiceUnavailable("API server unavailable")
			}
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
			return apierr.NewForbidden(wfv1.Resource("workflowtaskresults"), fakeNodeID, ctx.Err())
		})
		assert.Equal(t, 2, attempts)
		assert.True(t, apierr.IsServiceUnavailable(err), "returns the last transient error, got %v", err)
		assert.ErrorContains(t, err, "gave up writing task result after 1s: ")
	})
	t.Run("NonTransientContextErrorIsNotReplaced", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		we, _ := newFlakyTaskResultExecutor(t, 0, time.Minute)

		// The op's error wraps a context error, but the retries' own ctx is
		// still live, so this isn't giving up: the error comes back as is.
		failure := fmt.Errorf("reading response: %w", context.Canceled)
		attempts := 0
		err := we.sink.(*taskResultSink).retry(ctx, time.Minute, func(context.Context) error {
			attempts++
			if attempts == 1 {
				return apierr.NewServiceUnavailable("API server unavailable")
			}
			return failure
		})
		assert.Equal(t, 2, attempts)
		assert.Equal(t, failure, err)
	})
	t.Run("NonTransientErrorIsNotRetried", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		we, clientset := newFlakyTaskResultExecutor(t, 0, time.Minute)
		attempts := 0
		clientset.PrependReactor("*", "workflowtaskresults", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			attempts++
			return true, nil, apierr.NewForbidden(wfv1.Resource("workflowtaskresults"), fakeNodeID, nil)
		})

		err := we.sink.Send(ctx, wfv1.NodeResult{Progress: "1/2"})
		assert.True(t, apierr.IsForbidden(err), "got %v", err)
		assert.Equal(t, 1, attempts)
	})
}

func TestUntarMaliciousSymlink(t *testing.T) {
	// Create a temporary directory for the test
	tmpDir := t.TempDir()

	// Create a target directory outside the extraction root
	outsideDir := filepath.Join(tmpDir, "outside")
	err := os.Mkdir(outsideDir, 0755)
	require.NoError(t, err)

	// Create a file in the outside directory to verify it's NOT overwritten initially
	targetFile := filepath.Join(outsideDir, "pwned")
	err = os.WriteFile(targetFile, []byte("safe"), 0644)
	require.NoError(t, err)

	// Create the malicious tarball directly
	tarPath := filepath.Join(tmpDir, "malicious.tar.gz")
	f, err := os.Create(tarPath)
	require.NoError(t, err)
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	// 1. Create a symlink "link" -> absolute path of outsideDir
	absOutside, err := filepath.Abs(outsideDir)
	require.NoError(t, err)

	err = tw.WriteHeader(&tar.Header{
		Name:     "link",
		Typeflag: tar.TypeSymlink,
		Linkname: absOutside,
		Mode:     0777,
	})
	require.NoError(t, err)

	// 2. Create a file "link/pwned" that writes through the symlink
	fileContent := []byte("pwned")
	err = tw.WriteHeader(&tar.Header{
		Name:     "link/pwned",
		Typeflag: tar.TypeReg,
		Mode:     0644,
		Size:     int64(len(fileContent)),
	})
	require.NoError(t, err)
	_, err = tw.Write(fileContent)
	require.NoError(t, err)

	require.NoError(t, tw.Close())
	require.NoError(t, gw.Close())
	require.NoError(t, f.Close())

	// Debug: List tarball contents
	cmd := exec.CommandContext(t.Context(), "tar", "-tvzf", tarPath)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err)
	if err == nil {
		t.Logf("Tarball contents:\n%s", string(out))
	}

	// Destination directory for extraction
	destDir := filepath.Join(tmpDir, "dest")

	// Perform untar
	ctx := logging.TestContext(t.Context())
	err = untar(ctx, tarPath, destDir)
	// This should return an error because the symlink is outside the extraction root
	require.Error(t, err)

	// Check if the file outside was overwritten
	content, err := os.ReadFile(targetFile)
	require.NoError(t, err)

	// If content is "pwned", the vulnerability is reproduced.
	if string(content) == "pwned" {
		t.Logf("Tar slip symlink vulnerability reproduced: File outside was overwritten with '%s'", string(content))
	} else {
		t.Logf("Tar slip symlink vulnerability NOT reproduced: File content is '%s'", string(content))
	}

	// Assert that it IS "safe" (this should FAIL if vulnerable)
	assert.Equal(t, "safe", string(content), "File outside should NOT be overwritten")
}

func TestUnzipMaliciousSymlink(t *testing.T) {
	// Create a temporary directory for the test
	tmpDir := t.TempDir()

	// Create a target directory outside the extraction root
	outsideDir := filepath.Join(tmpDir, "outside")
	err := os.Mkdir(outsideDir, 0755)
	require.NoError(t, err)

	// Create a file in the outside directory
	targetFile := filepath.Join(outsideDir, "pwned")
	err = os.WriteFile(targetFile, []byte("safe"), 0644)
	require.NoError(t, err)

	// Create the malicious zip
	zipPath := filepath.Join(tmpDir, "malicious.zip")
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	zw := zip.NewWriter(f)

	// 1. Create a symlink "link" -> "../outside"
	header := &zip.FileHeader{
		Name:   "link",
		Method: zip.Store,
	}
	header.SetMode(0777 | os.ModeSymlink)
	w, err := zw.CreateHeader(header)
	require.NoError(t, err)
	_, err = w.Write([]byte("../outside"))
	require.NoError(t, err)

	// 2. Create a file "link/pwned"
	w, err = zw.Create("link/pwned")
	require.NoError(t, err)
	_, err = w.Write([]byte("pwned"))
	require.NoError(t, err)

	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())

	// Destination directory
	destDir := filepath.Join(tmpDir, "dest")

	// Perform unzip
	ctx := logging.TestContext(t.Context())
	// This should return an error because the symlink is outside the extraction root
	err = unzip(ctx, zipPath, destDir)
	require.Error(t, err)

	// Check if the file outside was overwritten
	content, err := os.ReadFile(targetFile)
	require.NoError(t, err)

	assert.Equal(t, "safe", string(content), "File outside should NOT be overwritten by unzip")
}

func TestWaitMainContainers(t *testing.T) {
	t.Run("delegates to the runtime executor's exit-code file watch", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		rt := &mocks.ContainerRuntimeExecutor{}
		rt.On("Wait", mock.Anything, mock.Anything).Return(nil)
		we := &WorkflowExecutor{
			paths:           PodPaths(),
			RuntimeExecutor: rt,
			Process: &Process{
				PodName:   fakePodName,
				Namespace: fakeNamespace,
			},
		}
		require.NoError(t, we.waitMainContainers(ctx, []string{"main"}))
		rt.AssertExpectations(t)
	})
}

// A pool pod's tasks each need their own runtime; one built from anything
// but the task's paths would read every task's outputs from the same place.
func TestNewExecutor_BuildsRuntimeFromTaskPaths(t *testing.T) {
	var got TaskPaths
	p := &Process{newRuntime: func(paths TaskPaths) ContainerRuntimeExecutor {
		got = paths
		return &mocks.ContainerRuntimeExecutor{}
	}}
	want, err := PodPaths().PoolTask("node-1")
	require.NoError(t, err)
	p.NewExecutor(Task{Paths: want}, LayoutLegacy, nil)
	assert.Equal(t, want, got)
}

// A pool pod links input artifacts like an init-less pod, so an output at
// an input's path is read from what main left there (staged by the looping
// emissary), not from the input it was given.
func TestIsBaseImagePathPool(t *testing.T) {
	we := &WorkflowExecutor{
		layout:  LayoutPool,
		Process: &Process{},
		Template: wfv1.Template{
			Container: &corev1.Container{},
			Inputs:    wfv1.Inputs{Artifacts: []wfv1.Artifact{{Name: "samedir", Path: "/samedir"}}},
		},
	}
	assert.True(t, we.isBaseImagePath("/samedir"))
	assert.True(t, we.isBaseImagePath("/samedir/nested"))
	assert.True(t, LayoutPool.linksInputArtifacts())
	assert.True(t, LayoutInitless.linksInputArtifacts())
	assert.False(t, LayoutLegacy.linksInputArtifacts())
}
