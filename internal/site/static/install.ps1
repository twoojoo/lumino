# Installs or updates Lumino to the latest release on Windows 10 and later:
#
#   irm https://twoojoo.github.io/lumino/install.ps1 | iex
#
# Puts lumino.exe in %LOCALAPPDATA%\Programs\Lumino with a Start menu entry; no
# administrator rights needed. The download must match SHA256SUMS.txt.

& {
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue' # the progress bar slows Windows PowerShell down a lot
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

  $release = 'https://github.com/twoojoo/lumino/releases/latest/download'
  $arch = 'amd64'
  if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64' -or $env:PROCESSOR_ARCHITEW6432 -eq 'ARM64') { $arch = 'arm64' }

  $tmp = Join-Path ([IO.Path]::GetTempPath()) ('lumino-' + [guid]::NewGuid())
  New-Item -ItemType Directory -Path $tmp | Out-Null
  try {
    $sums = Join-Path $tmp 'SHA256SUMS.txt'
    Invoke-WebRequest -UseBasicParsing "$release/SHA256SUMS.txt" -OutFile $sums
    $line = Get-Content $sums | Where-Object { $_ -match "^[0-9a-f]{64} [ *]lumino-[0-9A-Za-z.-]+-windows-$arch\.zip$" } | Select-Object -First 1
    if (-not $line) { throw "Lumino: the latest release has no package for Windows $arch" }
    $want = $line.Substring(0, 64)
    $name = $line.Substring(66)

    Write-Host "Downloading $name"
    $zip = Join-Path $tmp $name
    Invoke-WebRequest -UseBasicParsing "$release/$name" -OutFile $zip
    if ((Get-FileHash -Algorithm SHA256 $zip).Hash -ne $want) { throw "Lumino: checksum mismatch for ${name}: nothing was installed" }
    Expand-Archive -Path $zip -DestinationPath (Join-Path $tmp 'files')

    $dir = Join-Path $env:LOCALAPPDATA 'Programs\Lumino'
    $exe = Join-Path $dir 'lumino.exe'
    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    Copy-Item -Force (Join-Path $tmp 'files\lumino.exe') "$exe.new"
    # a running exe can be renamed but not overwritten; Lumino deletes the old
    # copy at its next start
    $previous = Test-Path $exe
    if ($previous) {
      try {
        if (Test-Path "$exe.old") { Remove-Item -Force "$exe.old" }
        Move-Item $exe "$exe.old"
      } catch {
        Remove-Item -Force "$exe.new" -ErrorAction SilentlyContinue
        throw "Lumino: can't replace ${exe}: close Lumino and run the command again"
      }
    }
    try {
      Move-Item "$exe.new" $exe
    } catch {
      if ($previous) { Move-Item "$exe.old" $exe }
      throw
    }
    Copy-Item -Force (Join-Path $tmp 'files\THIRD_PARTY_NOTICES.txt') $dir

    $link = (New-Object -ComObject WScript.Shell).CreateShortcut((Join-Path ([Environment]::GetFolderPath('Programs')) 'Lumino.lnk'))
    $link.TargetPath = $exe
    $link.WorkingDirectory = $env:USERPROFILE
    $link.Description = 'Database IDE'
    $link.Save()

    Write-Host "Installed $($name -replace '-windows.*$', '') in $exe"
    Write-Host 'Start it from the Start menu. If Lumino is open, restart it to use this version.'
  } finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
  }
}
