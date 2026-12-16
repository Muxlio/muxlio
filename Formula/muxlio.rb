class Muxlio < Formula
  desc "Durable workflow coordinator for AI agents and tools"
  homepage "https://github.com/Muxlio/muxlio"

  # BEGIN MUXLIO STABLE VERSION
  version "0.2.0"
  # END MUXLIO STABLE VERSION

  license "Apache-2.0"

  # Source build of the current main branch. Stable installs use the tested
  # prebuilt archives below and do not compile Go or npm packages.
  head do
    url "https://github.com/Muxlio/muxlio.git", branch: "main"
    depends_on "go" => :build
  end

  # Node runs the bundled compiler and UI. It is a runtime dependency for
  # both the prebuilt archives and HEAD builds.
  depends_on "node"

  # BEGIN MUXLIO STABLE RELEASE
  # Tested prebuilt archives from the immutable v0.2.0 release (d5bd2cd974243ba5b2b8ba6deab30556113472fd).
  # URLs and SHA-256 values are the published release assets, not a source checkout.
  on_macos do
    on_arm do
      url "https://github.com/Muxlio/muxlio/releases/download/v0.2.0/muxlio_0.2.0_darwin_arm64.tar.gz"
      sha256 "7d2a065638e5807f222d7b933db8723aebbabb1fc3610f5cc746e6c440220729"
    end
    on_intel do
      url "https://github.com/Muxlio/muxlio/releases/download/v0.2.0/muxlio_0.2.0_darwin_amd64.tar.gz"
      sha256 "e7aa94ac1ffe60d268f2ceeb1ff4170844db4af32e2ae67d4d4f00a7167700fb"
    end
  end
  on_linux do
    on_arm do
      url "https://github.com/Muxlio/muxlio/releases/download/v0.2.0/muxlio_0.2.0_linux_arm64.tar.gz"
      sha256 "e6bffcfc6a797709fc2d43cad300e798e9ee0887e190d4f9fbc302d13adbea14"
    end
    on_intel do
      url "https://github.com/Muxlio/muxlio/releases/download/v0.2.0/muxlio_0.2.0_linux_amd64.tar.gz"
      sha256 "945b0b11b752a04ff95f9ae595c72e537b28a3443df52fc6990133164bdee098"
    end
  end
  # END MUXLIO STABLE RELEASE

  def install
    if build.head?
      # Fresh HEAD clones have no node_modules; the UI build needs TypeScript
      # and PDF bundlers from workspace devDependencies.
      ENV["PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD"] = "1"
      system "npm", "ci", "--include=dev"
      system "bash", "scripts/build-release.sh", prefix.to_s, "package"
    else
      # The published archive has one top-level directory, which Homebrew
      # strips. What remains is the package prefix: bin, libexec, share,
      # skills, and version. Move those into the keg so the binaries stay
      # real files under bin (Homebrew then symlinks them into the prefix).
      # Runtime path resolution follows those symlinks back to this keg.
      # Do not call release-install: it refuses Cellar and other
      # package-manager prefixes. Drop the build-machine env file if a
      # local archive still contains one.
      rm "env" if File.exist?("env")
      bin.install "bin/muxlio", "bin/muxlio-mcp"
      libexec.install "libexec/muxlio"
      share.install "share/muxlio"
      prefix.install "skills" if File.directory?("skills")
      prefix.install "version" if File.exist?("version")
      chmod 0755, bin/"muxlio"
      chmod 0755, bin/"muxlio-mcp"
      Dir[libexec/"muxlio/adapters/*"].each do |adapter|
        next if File.directory?(adapter) || adapter.end_with?(".json")

        chmod 0755, adapter
      end
      Dir[share/"muxlio/compiler/node_modules/@esbuild/*/bin/esbuild"].each do |esbuild|
        chmod 0755, esbuild if File.file?(esbuild)
      end
    end
  end

  test do
    assert_match "muxlio ", shell_output("#{bin}/muxlio version")
    assert_match(/\A\d+\.\d+\.\d+/, shell_output("#{bin}/muxlio-mcp --version"))
    assert_path_exists bin/"muxlio-mcp"
    %w[
      agent-a2a agent-acp agent-antigravity agent-claude agent-codex
      agent-cursor agent-kiro agent-pi command decision-systemone
    ].each do |adapter|
      assert_path_exists libexec/"muxlio/adapters"/adapter
      assert_path_exists libexec/"muxlio/adapters"/"#{adapter}.json"
    end
    assert_path_exists share/"muxlio/ui/index.html"
    assert_path_exists share/"muxlio/ui/dist/app.css"
    assert_path_exists share/"muxlio/skills/SKILL.md"
    %w[echo task].each do |name|
      assert_path_exists share/"muxlio/templates/#{name}.json"
      (testpath/"#{name}.json").write shell_output("#{bin}/muxlio template #{name}")
      assert_match '"valid":true', shell_output("#{bin}/muxlio check #{name}.json --json")
    end
    (testpath/"input.json").write '{"message":"hello"}'
    assert_match '"succeeded"', shell_output("#{bin}/muxlio test echo.json --input input.json --json")
    assert_match '"succeeded"', shell_output("#{bin}/muxlio test task.json --input input.json --json")

    # The workspace has no npm project. Compilation must use the compiler and
    # SDK shipped beside the binary.
    (testpath/"value.ts").write <<~TS
      export const name: string = "bundled compiler";
    TS
    (testpath/"workflow.ts").write <<~TS
      import { defineWorkflow } from "@muxlio/sdk";
      import { name } from "./value.js";

      export default defineWorkflow({
        name,
        build(g) {
          g.output({ message: { expr: g.literal("hello") } });
        },
      });
    TS
    system bin/"muxlio", "build", "workflow.ts", "--out", "compiled.json"
    assert_path_exists testpath/"compiled.json"
    assert_match "hello", (testpath/"compiled.json").read
    refute_path_exists testpath/"package.json"
    refute_path_exists testpath/"node_modules"
  end
end
