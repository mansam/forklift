package cmd

import (
	"certificate-tool/internal/k8s"
	"k8s.io/klog/v2"
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

var prepare = &cobra.Command{
	Use:   "prepare",
	Short: "Creates the certification namespace, worker identity and credentials",
	Run: func(cmd *cobra.Command, args []string) {
		klog.Infof("Creating certification environment...")

		// Use values from appConfig
		config, err := clientcmd.BuildConfigFromFlags("", appConfig.Kubeconfig)
		if err != nil {
			panic(err)
		}
		clientset, err := kubernetes.NewForConfig(config)
		if err != nil {
			panic(err)
		}

		if err := k8s.EnsureNamespace(clientset, appConfig.TestNamespace); err != nil {
			panic(err)
		}
		saName := k8s.WorkerServiceAccount
		roleName := "forklift-cert-lease"
		if err := k8s.EnsureServiceAccount(clientset, appConfig.TestNamespace, saName); err != nil {
			panic(err)
		}
		populatorRole := k8s.NewRole(roleName, appConfig.TestNamespace)
		if err := k8s.EnsureRole(clientset, populatorRole); err != nil {
			panic(err)
		}

		populatorRoleBinding := k8s.NewRoleBinding(appConfig.TestNamespace, saName, roleName)
		if err := k8s.EnsureRoleBinding(clientset, populatorRoleBinding); err != nil {
			panic(err)
		}

		klog.Infof("Ensuring secret...")

		Secret := k8s.NewPopulatorSecret(
			appConfig.TestNamespace,
			appConfig.StorageSkipSSLVerification,
			appConfig.StoragePassword,
			appConfig.StorageUser,
			appConfig.StorageURL,
			appConfig.VspherePassword,
			appConfig.VsphereUser,
			stripHTTP(appConfig.VsphereURL),
			appConfig.SecretName,
		)
		if err := k8s.EnsureSecret(clientset, Secret); err != nil {
			panic(err)
		}
		klog.Infof("Environment created successfully.")
	},
}

func stripHTTP(url string) string {
	if strings.HasPrefix(url, "https://") {
		return url[8:]
	}
	if strings.HasPrefix(url, "http://") {
		return url[7:]
	}
	return url
}

func init() {
	RootCmd.AddCommand(prepare)
}
