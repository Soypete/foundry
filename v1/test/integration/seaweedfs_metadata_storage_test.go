//go:build integration
// +build integration

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/catalystcommunity/foundry/v1/internal/component/seaweedfs"
	"github.com/catalystcommunity/foundry/v1/internal/helm"
	"github.com/catalystcommunity/foundry/v1/internal/k8s"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestSeaweedFSMetadataStorage runs the real installer against the pinned
// chart. A new install must put master and filer data on PVCs. A release that
// was installed with hostPath must upgrade without changing its StatefulSets
// or restarting its pods when metadata_storage is unset.
func TestSeaweedFSMetadataStorage(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	ctx := context.Background()

	clusterName := fmt.Sprintf("foundry-sw-meta-%d", time.Now().Unix())
	kubeconfigData, cleanupKind := createKindCluster(ctx, t, clusterName)
	defer cleanupKind()

	helmClient, err := helm.NewClient(kubeconfigData, "default")
	require.NoError(t, err)
	defer helmClient.Close()
	k8sClient, err := k8s.NewClientFromKubeconfig(kubeconfigData)
	require.NoError(t, err)

	deployLocalPathProvisioner(t, ctx, helmClient, k8sClient)

	t.Run("new install uses PVCs", func(t *testing.T) {
		require.NoError(t, seaweedfs.Install(ctx, helmClient, k8sClient, metadataTestConfig("")))

		for sts, claim := range map[string]string{"seaweedfs-master": "data-seaweedfs", "seaweedfs-filer": "data-filer"} {
			s := getStatefulSet(t, ctx, k8sClient, sts)
			require.True(t, hasClaimTemplate(s, claim), "%s should have claim template %s", sts, claim)
			require.False(t, hasHostPathAt(s, "/data"), "%s data must not be a hostPath", sts)
			pvc, err := k8sClient.Clientset().CoreV1().PersistentVolumeClaims("seaweedfs").Get(ctx, claim+"-"+sts+"-0", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, corev1.ClaimBound, pvc.Status.Phase, "%s PVC should be bound", sts)
		}

		require.NoError(t, helmClient.Uninstall(ctx, helm.UninstallOptions{ReleaseName: "seaweedfs", Namespace: "seaweedfs", Wait: true, Timeout: 5 * time.Minute}))
		waitForNoPods(t, ctx, k8sClient, "seaweedfs", 3*time.Minute)
	})

	t.Run("existing hostPath release upgrades unchanged", func(t *testing.T) {
		require.NoError(t, seaweedfs.Install(ctx, helmClient, k8sClient, metadataTestConfig(seaweedfs.MetadataStorageHostPath)))

		before := map[string]*appsv1.StatefulSet{}
		uids := map[string]string{}
		for _, sts := range []string{"seaweedfs-master", "seaweedfs-filer"} {
			s := getStatefulSet(t, ctx, k8sClient, sts)
			require.True(t, hasHostPathAt(s, "/data"), "%s should start on hostPath", sts)
			before[sts] = s
			pod, err := k8sClient.Clientset().CoreV1().Pods("seaweedfs").Get(ctx, sts+"-0", metav1.GetOptions{})
			require.NoError(t, err)
			uids[sts] = string(pod.UID)
		}

		// Unset: the installer must see the existing release and keep hostPath.
		require.NoError(t, seaweedfs.Install(ctx, helmClient, k8sClient, metadataTestConfig("")))

		for _, sts := range []string{"seaweedfs-master", "seaweedfs-filer"} {
			s := getStatefulSet(t, ctx, k8sClient, sts)
			require.True(t, hasHostPathAt(s, "/data"), "%s must stay on hostPath", sts)
			require.Len(t, s.Spec.VolumeClaimTemplates, len(before[sts].Spec.VolumeClaimTemplates), sts)
			require.Equal(t, before[sts].Generation, s.Generation, "%s spec must not change", sts)
			pod, err := k8sClient.Clientset().CoreV1().Pods("seaweedfs").Get(ctx, sts+"-0", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, uids[sts], string(pod.UID), "%s pod must not restart", sts)
		}
	})
}

func metadataTestConfig(metadataStorage string) *seaweedfs.Config {
	return &seaweedfs.Config{
		Version:         "4.0.401",
		Namespace:       "seaweedfs",
		MasterReplicas:  1,
		VolumeReplicas:  1,
		FilerReplicas:   1,
		StorageClass:    "local-path",
		StorageSize:     "1Gi",
		S3Enabled:       true,
		S3Port:          8333,
		AccessKey:       "testadminkey",
		SecretKey:       "testadminsecret",
		Buckets:         []string{"test-bucket"},
		MetadataStorage: metadataStorage,
		Values:          map[string]interface{}{},
	}
}

func getStatefulSet(t *testing.T, ctx context.Context, c *k8s.Client, name string) *appsv1.StatefulSet {
	t.Helper()
	s, err := c.Clientset().AppsV1().StatefulSets("seaweedfs").Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	return s
}

func hasClaimTemplate(s *appsv1.StatefulSet, name string) bool {
	for _, c := range s.Spec.VolumeClaimTemplates {
		if c.Name == name {
			return true
		}
	}
	return false
}

// hasHostPathAt reports whether the first container mounts a hostPath volume at path.
func hasHostPathAt(s *appsv1.StatefulSet, path string) bool {
	hostPaths := map[string]bool{}
	for _, v := range s.Spec.Template.Spec.Volumes {
		if v.HostPath != nil {
			hostPaths[v.Name] = true
		}
	}
	for _, m := range s.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.MountPath == path && hostPaths[m.Name] {
			return true
		}
	}
	return false
}

func waitForNoPods(t *testing.T, ctx context.Context, c *k8s.Client, namespace string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pods, err := c.GetPods(ctx, namespace)
		if err == nil && len(pods) == 0 {
			return
		}
		time.Sleep(5 * time.Second)
	}
	t.Fatalf("pods in %s still present after %s", namespace, timeout)
}
