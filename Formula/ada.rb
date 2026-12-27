class Ada < Formula
  desc "Headless coding agent for shells, editors and CI"
  homepage "https://ada.agi.li"
  license "MIT"

  head do
    url "https://github.com/miantiao-me/ada.git", branch: "master"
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

  release = "2.0.0"
  checksums = {
    "darwin-arm64" => "bcdfaaf1323292edcddf33848656e29e3188531355b8b6dcf976a40d3dd05665",
    "linux-arm64"  => "0187c5423b2b95903ad8aaebdc3093453cffdef2c35bc8b19ef79a9bab786e30",
    "linux-x64"    => "42a23f838f1f3ddd1b996ddc7aacff3b918033dcd71cb9560f8dbb2497ce6d8a",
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
