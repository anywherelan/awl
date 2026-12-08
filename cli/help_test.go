package cli

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/anywherelan/awl/config"
)

func TestCLIHelp(t *testing.T) {
	commandName := binaryName + " " + CliCommandName

	t.Run("root", func(t *testing.T) {
		var output bytes.Buffer
		app := New(config.AppTypeAwl)
		require.NoError(t, app.RunWithWriter([]string{"cli", "--help"}, &output))
		help := output.String()

		require.Contains(t, help, "GLOBAL OPTIONS:")
		require.Contains(t, help, "--api_addr")
		require.Contains(t, help, "\nEXAMPLES:\n   "+commandName+" me status")
		require.Contains(t, help, commandName+" peers invite create")
		require.Contains(t, help, "\nLEARN MORE:\n")
	})

	t.Run("command group", func(t *testing.T) {
		var output bytes.Buffer
		app := New(config.AppTypeAwl)
		require.NoError(t, app.RunWithWriter([]string{"cli", "me", "--help"}, &output))

		require.Contains(t, output.String(), commandName+" me")
		require.Contains(t, output.String(), "Print your server status and network stats")
		require.NotContains(t, output.String(), "EXAMPLES:")
	})

	t.Run("leaf command", func(t *testing.T) {
		var output bytes.Buffer
		app := New(config.AppTypeAwl)
		require.NoError(t, app.RunWithWriter([]string{"cli", "peers", "add", "--help"}, &output))

		require.Contains(t, output.String(), commandName+" peers add")
		require.Contains(t, output.String(), "--allow-exit-node")
		require.NotContains(t, output.String(), "EXAMPLES:")
	})
}
