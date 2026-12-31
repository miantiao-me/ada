class Ada < Formula
  desc "Headless agent for terminals, editors and CI"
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

  release = "2.3.3"
  checksums = {
    "darwin-arm64" => "49b565babb6b66a673fa8f11489cf906c6d187fd46ad3077ccb33ad3b56f73ea",
    "linux-arm64"  => "cc039f544e8aedb6b6fe7359967b49c8503ad210913f1a5963037ef1edb1a5b8",
    "linux-x64"    => "aa205ecf7400d85a2cf822a731bc94b611ee650dc66205b399ee21d37fbb9753",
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
