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

  release = "2.3.1"
  checksums = {
    "darwin-arm64" => "ce2977e3e5d237907966573fb7fc9b0981c3e18b9c80e61e436af8a8446a0f63",
    "linux-arm64"  => "c4d55cb3e6d9a205257b412e2aba843c139f3271f62535ba94612f75294e7136",
    "linux-x64"    => "fd070fd16a663d63fcdf4514d3526c92688012b61103634fe91420546bc377d2",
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
