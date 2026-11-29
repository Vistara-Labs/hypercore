package hypercore

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	ctr "github.com/containerd/containerd"
	"github.com/containerd/containerd/content"
	"github.com/containerd/containerd/images"
	"github.com/containerd/containerd/namespaces"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/cobra"
	"vistara-node/pkg/defaults"
)

// ImageCommand builds workload images locally, without a registry.
func ImageCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "image", Short: "Build local workload images"}
	var ns, base, layer, name, pool string
	extend := &cobra.Command{
		Use:   "extend",
		Short: "Append a gzipped tar layer to a digest-pinned image and unpack it for microVMs",
		Long: "Writes a new single-platform image NAME@sha256:<manifest> into the containerd namespace and unpacks it " +
			"with the devmapper snapshotter, so restore-pool and warm-pool guests can use it with no registry round trip. " +
			"Prints the pinned reference to put in the hac's ref.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if pool != "" {
				if ns != "" {
					return errors.New("use --warm-pool or --containerd-ns, not both")
				}
				ns = WarmNamespace(pool)
			}
			if ns == "" || base == "" || layer == "" || name == "" {
				return errors.New("--base, --layer, --name and --warm-pool or --containerd-ns are required")
			}
			if !pinnedWorkload.MatchString(base) {
				return errors.New("--base must be digest-pinned")
			}
			ref, err := extendImage(cmd.Context(), ns, base, layer, name)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), ref)
			return nil
		},
	}
	extend.Flags().StringVar(&ns, "containerd-ns", "", "containerd namespace to build in")
	extend.Flags().StringVar(&pool, "warm-pool", "", "Build in this warm pool's containerd namespace")
	extend.Flags().StringVar(&base, "base", "", "Digest-pinned base image (pulled if missing)")
	extend.Flags().StringVar(&layer, "layer", "", "Gzipped tar of the files to add")
	extend.Flags().StringVar(&name, "name", "", "Repository name for the new image, e.g. localhost/hypercore-suite")
	cmd.AddCommand(extend)
	return cmd
}

func extendImage(ctx context.Context, ns, base, layerPath, name string) (string, error) {
	client, err := ctr.New(defaults.ContainerdSocket)
	if err != nil {
		return "", err
	}
	defer client.Close()
	ctx = namespaces.WithNamespace(ctx, ns)
	ctx, done, err := client.WithLease(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = done(context.Background()) }()
	img, err := client.GetImage(ctx, base)
	if err != nil {
		if img, err = client.Pull(ctx, base, ctr.WithPullUnpack, ctr.WithPullSnapshotter("devmapper")); err != nil {
			return "", fmt.Errorf("pulling base: %w", err)
		}
	}
	cs := client.ContentStore()
	platform := platforms.Only(platforms.MustParse("linux/amd64"))
	manifest, err := images.Manifest(ctx, cs, img.Target(), platform)
	if err != nil {
		return "", err
	}
	cfgBlob, err := content.ReadBlob(ctx, cs, manifest.Config)
	if err != nil {
		return "", err
	}
	var cfg ocispec.Image
	if err := json.Unmarshal(cfgBlob, &cfg); err != nil {
		return "", err
	}
	layerDesc, diffID, err := writeLayer(ctx, cs, layerPath)
	if err != nil {
		return "", err
	}
	// No timestamps: the same base and layer always produce the same image digest.
	cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, diffID)
	cfg.History = append(cfg.History, ocispec.History{CreatedBy: "hypercore image extend " + layerDesc.Digest.String()})
	cfgDesc, err := writeJSON(ctx, cs, ocispec.MediaTypeImageConfig, cfg, nil)
	if err != nil {
		return "", err
	}
	manifest.MediaType = ocispec.MediaTypeImageManifest
	manifest.Config = cfgDesc
	manifest.Layers = append(append([]ocispec.Descriptor{}, manifest.Layers...), layerDesc)
	gc := map[string]string{"containerd.io/gc.ref.content.config": cfgDesc.Digest.String()}
	for i, l := range manifest.Layers {
		gc["containerd.io/gc.ref.content.l."+strconv.Itoa(i)] = l.Digest.String()
	}
	manDesc, err := writeJSON(ctx, cs, ocispec.MediaTypeImageManifest, manifest, gc)
	if err != nil {
		return "", err
	}
	ref := name + "@" + manDesc.Digest.String()
	is := client.ImageService()
	record := images.Image{Name: ref, Target: manDesc}
	if _, err := is.Create(ctx, record); err != nil {
		if _, err = is.Update(ctx, record); err != nil {
			return "", err
		}
	}
	if err := ctr.NewImageWithPlatform(client, record, platform).Unpack(ctx, "devmapper"); err != nil {
		return "", fmt.Errorf("unpacking: %w", err)
	}
	return ref, nil
}

// writeLayer stores the gzipped layer and returns its descriptor and uncompressed digest.
func writeLayer(ctx context.Context, cs content.Store, path string) (ocispec.Descriptor, digest.Digest, error) {
	f, err := os.Open(path)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	diff := digest.Canonical.Digester()
	if _, err := io.Copy(diff.Hash(), zr); err != nil {
		return ocispec.Descriptor{}, "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return ocispec.Descriptor{}, "", err
	}
	comp := digest.Canonical.Digester()
	size, err := io.Copy(comp.Hash(), f)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return ocispec.Descriptor{}, "", err
	}
	desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: comp.Digest(), Size: size}
	labels := map[string]string{"containerd.io/uncompressed": diff.Digest().String()}
	if err := content.WriteBlob(ctx, cs, "extend-"+desc.Digest.Encoded(), f, desc, content.WithLabels(labels)); err != nil {
		return ocispec.Descriptor{}, "", err
	}
	return desc, diff.Digest(), nil
}

func writeJSON(ctx context.Context, cs content.Store, mediaType string, v any, labels map[string]string) (ocispec.Descriptor, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(b), Size: int64(len(b))}
	var opts []content.Opt
	if labels != nil {
		opts = append(opts, content.WithLabels(labels))
	}
	return desc, content.WriteBlob(ctx, cs, "extend-"+desc.Digest.Encoded(), bytesReader(b), desc, opts...)
}

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }
