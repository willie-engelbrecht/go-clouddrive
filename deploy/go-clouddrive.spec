# RPM for the Go-CloudDrive client; built by deploy/build-clients.sh from a prebuilt binary.
%global debug_package %{nil}
%global _build_id_links none

Name:           go-clouddrive
Version:        %{gocd_version}
Release:        %{gocd_release}
Summary:        Go-CloudDrive file sync client
License:        Proprietary
Source0:        gocd
Source1:        icon.png
Source2:        go-clouddrive.desktop
ExclusiveArch:  x86_64

%description
Keeps a local folder in sync with a Go-CloudDrive server. Files are encrypted
on this computer before they are uploaded.

%install
install -Dm755 %{SOURCE0} %{buildroot}%{_bindir}/gocd
install -Dm644 %{SOURCE1} %{buildroot}%{_datadir}/icons/hicolor/512x512/apps/go-clouddrive.png
install -Dm644 %{SOURCE2} %{buildroot}%{_datadir}/applications/go-clouddrive.desktop

%files
%{_bindir}/gocd
%{_datadir}/icons/hicolor/512x512/apps/go-clouddrive.png
%{_datadir}/applications/go-clouddrive.desktop
