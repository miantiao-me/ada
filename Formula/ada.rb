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

  release = "2.0.1"
  checksums = {
    "darwin-arm64" => "a01908b69beffa44a8ca9034c2adc89cd2abc44f16e46ca568dcbd5eaee23f43",
    "linux-arm64"  => "638db879d259dc46a89e2371bb2c1e66c788acbd82777671dde0447b95952767",
    "linux-x64"    => "8add23841743a0e9c3dbe14565e47b7d413cec8950f4058cee531481eab8eac5",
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
