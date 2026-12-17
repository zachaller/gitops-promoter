package constants

import "time"

const (
	// EventuallyTimeout is the default timeout for eventually assertions in tests.
	EventuallyTimeout = 90 * time.Second
	// WebhookReceiverPort is the port on which the webhook receiver listens for incoming HTTP requests.
	WebhookReceiverPort = 3333
	// KubeconfigSecretNamespace is the namespace where the kubeconfig secret is stored.
	KubeconfigSecretNamespace = "default"
	// KubeconfigSecretLabel is the label used to identify the kubeconfig secret.
	KubeconfigSecretLabel = "sigs.k8s.io/multicluster-runtime-kubeconfig"
	// KubeconfigSecretKey is the key in the kubeconfig secret that contains the kubeconfig data.
	KubeconfigSecretKey = "kubeconfig"
)

// Field owners for Server-Side Apply operations performed by each controller.
const (
	PromotionStrategyControllerFieldOwner                = "promoter.argoproj.io/promotionstrategy-controller"
	ChangeTransferPolicyHistoryControllerFieldOwner      = "promoter.argoproj.io/changetransferpolicyhistory-controller"
	ChangeTransferPolicyControllerFieldOwner             = "promoter.argoproj.io/changetransferpolicy-controller"
	ArgoCDCommitStatusControllerFieldOwner               = "promoter.argoproj.io/argocdcommitstatus-controller"
	TimedCommitStatusControllerFieldOwner                = "promoter.argoproj.io/timedcommitstatus-controller"
	WebRequestCommitStatusControllerFieldOwner           = "promoter.argoproj.io/webrequestcommitstatus-controller"
	DependentsSuccessfulCommitStatusControllerFieldOwner = "promoter.argoproj.io/dependentssuccessfulcommitstatus-controller"
	ScmProviderControllerFieldOwner                      = "promoter.argoproj.io/scmprovider-controller"
	ClusterScmProviderControllerFieldOwner               = "promoter.argoproj.io/clusterscmprovider-controller"
	GitRepositoryControllerFieldOwner                    = "promoter.argoproj.io/gitrepository-controller"
	PullRequestControllerFieldOwner                      = "promoter.argoproj.io/pullrequest-controller"
	RestoreActiveCommitControllerFieldOwner              = "promoter.argoproj.io/restoreactivecommit-controller"
	GitCommitStatusControllerFieldOwner                  = "promoter.argoproj.io/gitcommitstatus-controller"
	ScheduledCommitStatusControllerFieldOwner            = "promoter.argoproj.io/scheduledcommitstatus-controller"
	CommitStatusControllerFieldOwner                     = "promoter.argoproj.io/commitstatus-controller"
	ControllerConfigurationControllerFieldOwner          = "promoter.argoproj.io/controllerconfiguration-controller"
)
