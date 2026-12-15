// Copyright 2021 dfuse Platform Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package check

import (
	"fmt"
	"slices"
	"strings"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	"github.com/streamingfast/bstream"
	"github.com/streamingfast/cli"
	"github.com/streamingfast/cli/sflags"
	"github.com/streamingfast/dstore"
	firecore "github.com/streamingfast/firehose-core"
	"github.com/streamingfast/firehose-core/types"
	"go.uber.org/zap"
	"golang.org/x/exp/maps"
)

func NewCheckCommand[B firecore.Block](chain *firecore.Chain[B], rootLog *zap.Logger) *cobra.Command {
	toolsCheckCmd := &cobra.Command{Use: "check", Short: "Various checks for deployment, data integrity & debugging"}

	toolsCheckForksCmd := &cobra.Command{
		Use:   "forks <forked-blocks-store-url>",
		Short: "Reads all forked blocks you have and print longest linkable segments for each fork",
		Args:  cobra.ExactArgs(1),
	}

	var (
		toolsCheckMergedBlocksCmd = &cobra.Command{
			// TODO: Not sure, it's now a required thing, but we could probably use the same logic as `start`
			//       and avoid altogether passing the args. If this would also load the config and everything else,
			//       that would be much more seamless!
			Use:   "merged-blocks <store-url>",
			Short: "Checks for any holes in merged blocks as well as ensuring merged blocks integrity",
			Long: cli.Dedent(`
				Checks for any holes in merged blocks as well as ensuring merged blocks integrity.

				The check runs at one of three levels, each one doing everything the previous one does:

				- Fast (default): lists the file names only and finds missing files. No file is downloaded.
				- Slow (--validate-blocks): downloads and reads every file. Checks that its blocks are
				  within the bundle boundaries of the file name, in order and that they link into a
				  single chain. Block payloads are not decoded.
				- Slower (--validate-payloads): also decodes every block payload against its protobuf
				  type, which catches payloads that are truncated or not of the type they claim. It is
				  CPU heavy, --parallel spreads it over several files.
			`),
			Args: cobra.ExactArgs(1),
		}
	)

	toolsCheckCmd.AddCommand(newCheckMergedBlockBatchCmd())
	toolsCheckCmd.AddCommand(newCheckOneBlocksCmd())
	toolsCheckCmd.AddCommand(toolsCheckForksCmd)
	toolsCheckCmd.AddCommand(toolsCheckMergedBlocksCmd)

	toolsCheckCmd.PersistentFlags().StringP("range", "r", "", "Block range to use for the check")

	toolsCheckMergedBlocksCmd.Flags().BoolP("validate-blocks", "b", false, "Slow: download and read every merged-blocks file and validate its content: block numbers within the bundle boundaries claimed by the file name, block ordering and chain linkability. Block payloads are not decoded. Without it only the file names are listed (fast), which finds holes but not corrupted bundles")
	toolsCheckMergedBlocksCmd.Flags().Bool("validate-payloads", false, "Slower: everything --validate-blocks does (implied) plus decoding every block payload against its protobuf type, to catch payloads that are truncated or not of the type they claim. CPU heavy, raise --parallel to use more cores")
	toolsCheckMergedBlocksCmd.Flags().Int("parallel", 8, "Number of merged-blocks files read at the same time with --validate-blocks or --validate-payloads. Results are still linked and printed in file order, so the output is the same as with 1; more adds load on the store and, with --validate-payloads, uses more cores")
	toolsCheckMergedBlocksCmd.Flags().Bool("validate-block-count", true, "With --validate-blocks or --validate-payloads, report each file holding fewer blocks than the bundle size ('Segment ... contained only N blocks'). Set to false on chains that skip block numbers (Solana skips slots), where most files are short. Holes are reported either way")

	toolsCheckForksCmd.Flags().Uint64("min-depth", 1, "Only show forks that are at least this deep")
	toolsCheckForksCmd.Flags().Uint64("after-block", 0, "Only show forks that happened after this block number, if value is not 0")

	toolsCheckMergedBlocksCmd.RunE = createToolsCheckMergedBlocksE(chain, rootLog)
	toolsCheckMergedBlocksCmd.Example = firecore.ExamplePrefixed(chain, "tools check merged-blocks", `
		"./sf-data/storage/merged-blocks"
		"az://<project>/<bucket>/<path>" -r ":1_000_000"
		"az://<project>/<bucket>/<path>" -r "100_000:1_000_000"
		"az://<project>/<bucket>/<path>" -r "100_000:1_000_000" -b
		"s3://<project>/<bucket>/<path>" -b --parallel 32
		"gs://<project>/<bucket>/<path>" -r "100_000:101_000" --validate-payloads
	`)

	toolsCheckForksCmd.RunE = toolsCheckForksE

	return toolsCheckCmd
}

func createToolsCheckMergedBlocksE[B firecore.Block](chain *firecore.Chain[B], rootLog *zap.Logger) firecore.CommandExecutor {
	return func(cmd *cobra.Command, args []string) error {
		storeURL := args[0]
		fileBlockSize, err := firecore.GetMergedBlocksBundleSizeFlag(cmd)
		if err != nil {
			return err
		}

		blockRange, err := types.GetBlockRangeFromFlagDefault(cmd, "range", types.NewOpenRange(0))
		if err != nil {
			return err
		}

		return CheckMergedBlocksWithOptions(cmd.Context(), chain, rootLog, storeURL, fileBlockSize, blockRange, MergedBlocksCheckOptions{
			ValidateBlocks:     sflags.MustGetBool(cmd, "validate-blocks"),
			ValidateBlockCount: sflags.MustGetBool(cmd, "validate-block-count"),
			ValidatePayloads:   sflags.MustGetBool(cmd, "validate-payloads"),
			Parallel:           sflags.MustGetInt(cmd, "parallel"),
		})
	}
}

func toolsCheckForksE(cmd *cobra.Command, args []string) error {
	storeURL := args[0]

	blocksStore, err := dstore.NewDBinStore(storeURL)
	cli.NoError(err, "unable to create blocks store")

	oneBlockFiles := []*bstream.OneBlockFile{}
	oneBlockFilesByID := map[string]*bstream.OneBlockFile{}
	err = blocksStore.Walk(cmd.Context(), "", func(filename string) error {
		file, err := bstream.NewOneBlockFile(filename)
		cli.NoError(err, "unable to parse block filename %q", filename)

		oneBlockFiles = append(oneBlockFiles, file)
		oneBlockFilesByID[file.ID] = file
		return nil
	})
	cli.NoError(err, "unable to walk blocks store")

	if len(oneBlockFiles) == 0 {
		fmt.Println("No forked blocks found")
	}

	parentOf := map[string]*bstream.OneBlockFile{}
	for _, file := range oneBlockFiles {
		parentOf[file.ID] = oneBlockFilesByID[file.PreviousID]
	}

	// All forks indexed by their lowest height parent, list is always sorted by height
	links := map[string][]*bstream.OneBlockFile{}
	for _, file := range oneBlockFiles {
		links[file.ID] = []*bstream.OneBlockFile{file}
	}

	for {
		changed := false
		for root, chain := range links {
			if parent := parentOf[root]; parent != nil {
				delete(links, root)
				links[parent.ID] = append([]*bstream.OneBlockFile{parent}, chain...)
				changed = true
			}

		}
		if !changed {
			break
		}
	}

	sortedKeys := maps.Keys(links)
	slices.SortFunc(sortedKeys, func(a, b string) int {
		if links[a][0].Num < links[b][0].Num {
			return -1
		}

		if links[a][0].Num == links[b][0].Num {
			return 0
		}

		return 1
	})

	minDepth := sflags.MustGetInt(cmd, "min-depth")
	afterBlock := sflags.MustGetUint64(cmd, "after-block")

	for _, key := range sortedKeys {
		link := links[key]

		if len(link) < int(minDepth) {
			continue
		}

		if afterBlock != 0 && link[0].Num <= afterBlock {
			continue
		}

		chain := make([]string, len(link))
		for i, segment := range link {
			spaces := strings.Repeat(" ", (i)+2)

			canonical := ""
			if i == 0 {
				canonical = " (on chain)"
			}

			chain[i] = fmt.Sprintf(spaces+"#%d [%s <= %s%s]", blockNumber(segment.Num), segment.ID, segment.PreviousID, canonical)
		}

		fmt.Printf("Fork Depth %d\n%s\n\n", len(link), strings.Join(chain, "\n"))
	}

	return nil
}

type blockNumber uint64

func (b blockNumber) String() string {
	return fmt.Sprintf("#%s", humanize.Comma(int64(b)))
}
