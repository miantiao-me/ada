class Ada < Formula
  desc "Headless agent for shells, editors and CI"
  homepage "https://ada.agi.li"
  license "MIT"

  head do
    url "https://github.com/miantiao-me/ada.git", branch: "main"
    depends_on "go" => :build
  end

  target = nil
  on_macos do
    depends_on arch: :arm64
    target = "darwin-arm64"
  end
  on_linux do
    on_arm { target = "linux-arm64" }
    on_intel { target = "linux-x64" }
  end

  release = "2.2.0"
  checksums = {
    "darwin-arm64" => "c2f69d530ef79cd0ff67282962b9a61634a69a37711c890293da0d76bd41a0d1",
    "linux-arm64"  => "4861bbd64bf2a6777be7d4d00f635bb3f9d1bfc48fc187915fcfff7c494aa261",
    "linux-x64"    => "cf7b8e86e36ce46daa628fc2dd79185af147a3b95d3d7106ba8438257d874ad8",
  }
  version release
  url "https://github.com/miantiao-me/ada/releases/download/v#{release}/ada-#{target}", using: :nounzip
  sha256 checksums.fetch(target)

  def install
    if build.head?
      system "make", "build"
      bin.install "build/ada"
    else
      bin.install File.basename(stable.url) => "ada"
      (bin/"ada").chmod 0755
    end
  end

  test do
    assert_equal "ada #{build.head? ? "dev" : version}", shell_output("#{bin}/ada --version").strip
    assert_match "brew upgrade ada", shell_output("#{bin}/ada update --check")
  end
end
