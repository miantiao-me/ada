class Ada < Formula
  desc "Headless agent for shells, editors and CI"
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

  release = "2.1.0"
  checksums = {
    "darwin-arm64" => "a1526c92655668e7b3fd1075085f02c144cb573b20425effebcd55402240c323",
    "linux-arm64"  => "39006a9be879e1b2a1bd91fecf3e2d861bc14f56d831f1d27a0d8c1e9f265a7c",
    "linux-x64"    => "c14af40af4089ba8d93af2b8d15016894b00934dc0e43e3decc74d4de111ebf5",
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
