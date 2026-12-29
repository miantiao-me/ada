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

  release = "2.3.2"
  checksums = {
    "darwin-arm64" => "0de57ab2d6676f63714b73366d9a440fb674ee1a9d3af4de2e243a2382745907",
    "linux-arm64"  => "7e80a22cde2f70abc59812f22ca269e33383c23214f87a6364ecc526893360de",
    "linux-x64"    => "6f8edf63d3678e228b3065ac7802ed6cdcc19d4a0872ad1db7c6e4ef5458e78a",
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
