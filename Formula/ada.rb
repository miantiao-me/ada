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

  release = "2.0.2"
  checksums = {
    "darwin-arm64" => "20fdff4ec9857eb34b04906e67e2b8cf116a2f849935751995d3bab0b952d6d9",
    "linux-arm64"  => "e9281d24d7871ff4e0ff4634e4df39c25e1e2dfbb3faba2e6b715ac46b47740f",
    "linux-x64"    => "9ba83847abeea6cc7ae7997c734e655e1f8e7b34d93d1ba8eb2d669901cd2d37",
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
