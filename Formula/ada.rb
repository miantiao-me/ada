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

  release = "2.3.4"
  checksums = {
    "darwin-arm64" => "f33b7c4df3f99cef66ad834b9be13e40efd269593f9ce2427a1bd225a0523785",
    "linux-arm64"  => "1cd9897fd31ff57e3b26f3e19317bcd73ddd99ab0327cce2c5d34d4562e2b84d",
    "linux-x64"    => "6bcb1258a59f69153b9f54a211a16c7c0424c0498299ce797509e030a4f62ae0",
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
