package inproc

import (
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/kubectl/pkg/cmd/auth"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

// replaceCanI runs "kubectl auth can-i" without its direct call of os.Exit,
// which would end this process when the answer is "no".
func replaceCanI(root *cobra.Command, flags *genericclioptions.ConfigFlags, streams genericiooptions.IOStreams) {
	old, _, err := root.Find([]string{"auth", "can-i"})
	if err != nil || old.Name() != "can-i" {
		return
	}
	old.Run = func(cmd *cobra.Command, args []string) {
		get := func(name string) bool { return cmdutil.GetFlagBool(cmd, name) }
		o := &auth.CanIOptions{IOStreams: streams, AllNamespaces: get("all-namespaces"), Quiet: get("quiet"), List: get("list"),
			NoHeaders: get("no-headers"), Subresource: cmdutil.GetFlagString(cmd, "subresource")}
		cmdutil.CheckErr(o.Complete(cmdutil.NewFactory(cmdutil.NewMatchVersionFlags(flags)), args))
		cmdutil.CheckErr(o.Validate())
		if o.List {
			cmdutil.CheckErr(o.RunAccessList())
			return
		}
		allowed, err := o.RunAccessCheck()
		if err == nil && !allowed {
			err = cmdutil.ErrExit
		}
		cmdutil.CheckErr(err)
	}
}
