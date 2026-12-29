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

  release = "2.3.0"
  checksums = {
    "darwin-arm64" => "ec46a3acf839d68d5a22a67d79f31566403fcbc8604732bf03f6228fdda7766c",
    "linux-arm64"  => "917007fcd0825314506751a4e5821a429eea6243b53e49580b6254a19e9f579b",
    "linux-x64"    => "ab0b26f77345a0d2fe7c684e95c8db56768d28ffb2106dabf3b2de4f585082fd",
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
