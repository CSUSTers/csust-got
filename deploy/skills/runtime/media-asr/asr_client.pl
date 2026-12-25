#!/usr/bin/perl
use strict;
use warnings;
use Digest::SHA;
use Encode qw(decode encode FB_CROAK);
use File::Path qw(make_path);
use IO::Socket::UNIX;
use JSON::PP;
use MIME::Base64 qw(decode_base64);
use POSIX qw(strftime);
use Socket qw(SOCK_STREAM);

my $socket_path = $ENV{MEDIA_ASR_SOCKET_PATH}
    // '/skills/media-asr/.asr-sidecar/asr.sock';
my $json = JSON::PP->new->utf8->canonical;
my $json_text = JSON::PP->new->canonical;

binmode STDOUT, ':encoding(UTF-8)';
binmode STDERR, ':encoding(UTF-8)';

my $mode = shift @ARGV // '';

sub usage {
    die <<'USAGE';
usage:
  asr_client.pl probe
  asr_client.pl url [--lang zh|auto|en|ja] [--wait 25] [--format segments|text] [--out /workspace/asr.md] [URL]
  asr_client.pl file <LOCAL_AUDIO_PATH> [--lang zh|auto|en|ja] [--wait 25] [--format segments|text] [--out /workspace/asr.md]
  asr_client.pl wait <JOB_ID> [--wait 55] [--format segments|text] [--out /workspace/asr.md]
  asr_client.pl read <JOB_ID> [--offset 0] [--limit 8000] [--format segments|text]
  asr_client.pl frames-url [--max-frames 8] [--timestamps 15,60,120] [--out-dir /workspace/.tg_media/frames] [URL]
  asr_client.pl frames-file <LOCAL_VIDEO_PATH> [--max-frames 8] [--timestamps 15,60,120] [--out-dir /workspace/.tg_media/frames]
  asr_client.pl download-url [--mode video|audio] [--wait 85] [--ttl 1800] [--out-dir /workspace/media_downloads] [URL]
  asr_client.pl download-wait <JOB_ID> [--wait 85] [--ttl 1800] [--out-dir /workspace/media_downloads]
USAGE
}

sub parse_opts {
    my ($args_ref, $defaults) = @_;
    my %opts = %{$defaults};
    my @pos;
    while (@{$args_ref}) {
        my $a = shift @{$args_ref};
        if ($a eq '--lang') {
            $opts{lang} = shift @{$args_ref} // usage();
        } elsif ($a eq '--wait') {
            $opts{wait} = int(shift @{$args_ref} // 0);
        } elsif ($a eq '--out') {
            $opts{out} = shift @{$args_ref} // usage();
        } elsif ($a eq '--format') {
            $opts{format} = shift @{$args_ref} // usage();
        } elsif ($a eq '--offset') {
            $opts{offset} = int(shift @{$args_ref} // 0);
        } elsif ($a eq '--limit') {
            $opts{limit} = int(shift @{$args_ref} // 8000);
        } elsif ($a eq '--max-frames') {
            $opts{max_frames} = int(shift @{$args_ref} // 8);
        } elsif ($a eq '--timestamps') {
            $opts{timestamps} = shift @{$args_ref} // usage();
        } elsif ($a eq '--out-dir') {
            $opts{out_dir} = shift @{$args_ref} // usage();
        } elsif ($a eq '--mode') {
            $opts{mode} = shift @{$args_ref} // usage();
        } elsif ($a eq '--ttl') {
            $opts{ttl} = int(shift @{$args_ref} // 1800);
        } elsif ($a eq '--force-refresh') {
            $opts{force_refresh} = 1;
        } elsif ($a =~ /^--/) {
            usage();
        } else {
            push @pos, $a;
        }
    }
    return (\%opts, \@pos);
}

sub unix_http {
    my ($method, $path, $content_type, $body_bytes, $timeout_sec) = @_;
    $timeout_sec //= 105;
    $body_bytes //= '';

    $SIG{ALRM} = sub { die "Media ASR sidecar request timed out\n" };
    alarm $timeout_sec;

    my $sock = IO::Socket::UNIX->new(
        Type => SOCK_STREAM,
        Peer => $socket_path,
    ) or die "Media ASR sidecar socket is unavailable\n";
    binmode $sock;

    my $req = "$method $path HTTP/1.1\r\n"
            . "Host: localhost\r\n"
            . "Connection: close\r\n"
            . "Content-Length: " . length($body_bytes) . "\r\n";
    if (defined $content_type && $content_type ne '') {
        $req .= "Content-Type: $content_type\r\n";
    }
    $req .= "\r\n";

    print {$sock} $req or die "Failed to write request headers\n";
    if (length($body_bytes) > 0) {
        print {$sock} $body_bytes or die "Failed to write request body\n";
    }

    local $/;
    my $raw = <$sock>;
    close $sock;
    alarm 0;

    die "Empty response from Media ASR sidecar\n" if !defined $raw || $raw eq '';
    my ($head, $body) = split /\r\n\r\n/, $raw, 2;
    die "Malformed HTTP response from Media ASR sidecar\n" if !defined $body;

    my @hlines = split /\r\n/, $head;
    my $status_line = shift @hlines // '';
    my ($status_code) = ($status_line =~ m{^HTTP/\d+\.\d+\s+(\d+)});
    $status_code = int($status_code // 0);

    my %headers;
    for my $hl (@hlines) {
        if ($hl =~ /^([^:]+):\s*(.*)$/) {
            $headers{lc($1)} = $2;
        }
    }
    if (($headers{'transfer-encoding'} // '') =~ /chunked/i) {
        my $decoded = '';
        my $pos = 0;
        my $len = length($body);
        while ($pos < $len) {
            my $crlf = index($body, "\r\n", $pos);
            last if $crlf < 0;
            my $hex = substr($body, $pos, $crlf - $pos);
            $hex =~ s/;.*$//;
            my $chunk_len = hex($hex);
            $pos = $crlf + 2;
            last if $chunk_len == 0;
            $decoded .= substr($body, $pos, $chunk_len);
            $pos += $chunk_len + 2;
        }
        $body = $decoded;
    }

    my $parsed = eval { $json->decode($body) };
    return ($status_code, $parsed, $body);
}

sub fail_api {
    my ($code, $parsed) = @_;
    if (ref($parsed) eq 'HASH') {
        my $detail = $parsed->{detail};
        if (ref($detail) eq 'HASH') {
            my $ec = $detail->{error_code} // 'ERR_API';
            my $msg = $detail->{message} // 'Request failed';
            die "Media ASR error ($ec): $msg\n";
        }
    }
    die "Media ASR sidecar returned HTTP $code\n";
}

sub fetch_full_transcript {
    my ($job_id, $fmt) = @_;
    my $offset = 0;
    my $full = '';
    while (1) {
        my ($code, $res) = unix_http('GET', "/jobs/$job_id/transcript?format=$fmt&offset=$offset&limit=40000", undef, '', 30);
        fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH';
        $full .= ($res->{content} // '');
        last if $res->{eof};
        my $next = int($res->{next_offset} // 0);
        last if $next <= $offset;
        $offset = $next;
    }
    return $full;
}

sub format_duration {
    my ($sec) = @_;
    $sec = int($sec // 0);
    my $h = int($sec / 3600);
    my $m = int(($sec % 3600) / 60);
    my $s = $sec % 60;
    return $h > 0 ? sprintf('%02d:%02d:%02d', $h, $m, $s) : sprintf('%02d:%02d', $m, $s);
}

sub emit_job_result {
    my ($job, $opts) = @_;
    my $status = $job->{status} // 'unknown';
    my $job_id = $job->{job_id} // '';
    my $dur_str = format_duration($job->{duration_seconds});

    print "job_id: $job_id\n";
    print "status: $status\n";
    print "stage: " . ($job->{stage} // '') . "\n";
    print "model: " . ($job->{model} // '') . "\n";
    print "title: " . ($job->{title} // '') . "\n" if ($job->{title} // '') ne '';
    print "uploader: " . ($job->{uploader} // '') . "\n" if ($job->{uploader} // '') ne '';
    print "url: " . ($job->{webpage_url} // '') . "\n" if ($job->{webpage_url} // '') ne '';
    print "duration: $dur_str (" . ($job->{duration_seconds} // 0) . "s)\n" if ($job->{duration_seconds} // 0) > 0;
    print "chunks: " . ($job->{chunks_done} // 0) . "/" . ($job->{chunk_count} // 0) . "\n" if ($job->{chunk_count} // 0) > 0;
    print "deduped: true\n" if $job->{deduped};
    print "cache_hit: true\n" if $job->{cache_hit};
    print "elapsed_seconds: " . ($job->{elapsed_seconds} // 0) . "\n";

    if ($status eq 'failed') {
        my $ec = $job->{error_code} // 'ERR_FAILED';
        my $em = $job->{error_message} // 'Transcription failed';
        die "Media ASR job failed ($ec): $em\n";
    }
    if ($status ne 'done') {
        print "\nJob is still running. Continue waiting with:\n";
        print "perl /skills/media-asr/asr_client.pl wait $job_id --wait 85"
            . (defined $opts->{out} ? " --out $opts->{out}" : '') . "\n";
        return;
    }

    my $fmt = $opts->{format} // 'segments';
    my $full = fetch_full_transcript($job_id, $fmt);
    my $total_chars = length($full);
    print "transcript_chars: $total_chars\n";

    if (defined $opts->{out} && $opts->{out} ne '') {
        my $out_path = $opts->{out};
        open my $fh, '>:encoding(UTF-8)', $out_path
            or die "Failed to write transcript to $out_path: $!\n";
        print {$fh} "# " . (($job->{title} // '') ne '' ? $job->{title} : "ASR Transcript ($job_id)") . "\n\n";
        print {$fh} "- Uploader: " . $job->{uploader} . "\n" if ($job->{uploader} // '') ne '';
        print {$fh} "- URL: " . $job->{webpage_url} . "\n" if ($job->{webpage_url} // '') ne '';
        print {$fh} "- Duration: $dur_str\n";
        print {$fh} "- Model: " . ($job->{model} // '') . "\n";
        print {$fh} "- Chars: $total_chars\n\n## Transcript\n\n$full\n";
        close $fh;
        print "saved_to: $out_path\n";
        if ($total_chars <= 6000) {
            print "\n--- TRANSCRIPT ---\n$full\n";
        } else {
            my $preview = substr($full, 0, 1500);
            print "\n--- PREVIEW (first 1500 of $total_chars chars; use read tool on $out_path for full text) ---\n$preview\n";
        }
        return;
    }

    if ($total_chars <= 8500) {
        print "\n--- TRANSCRIPT ---\n$full\n";
    } else {
        my $slice = substr($full, 0, 8000);
        print "\n--- TRANSCRIPT (chars 0..8000 of $total_chars; use 'read $job_id --offset 8000 --limit 8000' for more) ---\n$slice\n";
    }
}

if ($mode eq 'probe') {
    my ($code, $res) = unix_http('GET', '/ping', undef, '', 10);
    fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH' || !$res->{ok};
    print "ok: true\n";
    print "model: " . ($res->{model} // '') . "\n";
    print "upstream_concurrency: " . ($res->{upstream_concurrency} // 1) . "\n" if defined $res->{upstream_concurrency};
    print "segment_seconds: " . ($res->{segment_seconds} // 300) . "\n" if defined $res->{segment_seconds};
    print "active_jobs: " . ($res->{active_jobs} // 0) . "\n";
    print "queued_jobs: " . ($res->{queued_jobs} // 0) . "\n";
    print "inflight_urls: " . ($res->{inflight_urls} // 0) . "\n" if defined $res->{inflight_urls};
    print "cache_entries: " . ($res->{cache_entries} // 0) . "\n" if defined $res->{cache_entries};
    exit 0;
}

if ($mode eq 'url') {
    my ($opts, $pos) = parse_opts(\@ARGV, { lang => 'zh', wait => 85, format => 'segments', out => undef, force_refresh => 0 });
    my $raw_url = @{$pos} ? shift @{$pos} : do { local $/; <STDIN> // '' };
    $raw_url =~ s/^\s+|\s+\z//g;
    die "usage: asr_client.pl url [--lang zh] [--wait 25] [--out PATH] [--force-refresh] URL\n"
        if $raw_url !~ m{^https?://[^\s]+$} || length($raw_url) > 2048;
    $opts->{wait} = 95 if $opts->{wait} > 95;
    $opts->{wait} = 0  if $opts->{wait} < 0;

    my $payload = $json->encode({
        url => $raw_url,
        language => $opts->{lang},
        wait_seconds => $opts->{wait},
        force_refresh => $opts->{force_refresh} ? JSON::PP::true : JSON::PP::false,
    });
    my ($code, $res) = unix_http('POST', '/jobs/url', 'application/json', $payload, $opts->{wait} + 20);
    fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH';
    emit_job_result($res, $opts);
    exit 0;
}

if ($mode eq 'file') {
    my ($opts, $pos) = parse_opts(\@ARGV, { lang => 'zh', wait => 85, format => 'segments', out => undef });
    my $file_path = shift @{$pos} // usage();
    die "File does not exist or is unreadable: $file_path\n" if !-f $file_path || !-r $file_path;
    my $size = -s $file_path;
    die "File exceeds 100MB upload limit\n" if $size > 100 * 1024 * 1024;
    $opts->{wait} = 95 if $opts->{wait} > 95;
    $opts->{wait} = 0  if $opts->{wait} < 0;

    open my $fh, '<:raw', $file_path or die "Cannot open $file_path: $!\n";
    local $/;
    my $file_bytes = <$fh>;
    close $fh;

    my $base = $file_path;
    $base =~ s{^.*/}{};
    $base =~ s/[^A-Za-z0-9._-]/_/g;
    $base = 'audio.bin' if $base eq '';

    my $boundary = '----GotAsrBoundary' . time() . int(rand(1000000));
    my $body = "--$boundary\r\n"
             . "Content-Disposition: form-data; name=\"language\"\r\n\r\n"
             . $opts->{lang} . "\r\n"
             . "--$boundary\r\n"
             . "Content-Disposition: form-data; name=\"wait_seconds\"\r\n\r\n"
             . $opts->{wait} . "\r\n"
             . "--$boundary\r\n"
             . "Content-Disposition: form-data; name=\"file\"; filename=\"$base\"\r\n"
             . "Content-Type: application/octet-stream\r\n\r\n"
             . $file_bytes . "\r\n"
             . "--$boundary--\r\n";

    my ($code, $res) = unix_http('POST', '/jobs/file', "multipart/form-data; boundary=$boundary", $body, $opts->{wait} + 25);
    fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH';
    emit_job_result($res, $opts);
    exit 0;
}

if ($mode eq 'wait') {
    my ($opts, $pos) = parse_opts(\@ARGV, { wait => 85, format => 'segments', out => undef });
    my $job_id = shift @{$pos} // usage();
    die "Invalid job_id\n" if $job_id !~ /^[a-f0-9]{6,32}$/;
    $opts->{wait} = 95 if $opts->{wait} > 95;
    $opts->{wait} = 0  if $opts->{wait} < 0;

    my ($code, $res) = unix_http('GET', "/jobs/$job_id?wait_seconds=$opts->{wait}", undef, '', $opts->{wait} + 20);
    fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH';
    emit_job_result($res, $opts);
    exit 0;
}

if ($mode eq 'read') {
    my ($opts, $pos) = parse_opts(\@ARGV, { offset => 0, limit => 8000, format => 'segments' });
    my $job_id = shift @{$pos} // usage();
    die "Invalid job_id\n" if $job_id !~ /^[a-f0-9]{6,32}$/;
    my $fmt = ($opts->{format} eq 'text') ? 'text' : 'segments';
    my $offset = $opts->{offset} < 0 ? 0 : $opts->{offset};
    my $limit = $opts->{limit} > 10000 ? 10000 : ($opts->{limit} < 100 ? 100 : $opts->{limit});

    my ($code, $res) = unix_http('GET', "/jobs/$job_id/transcript?format=$fmt&offset=$offset&limit=$limit", undef, '', 25);
    fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH';
    print "job_id: $job_id\n";
    print "offset: " . ($res->{offset} // 0) . " / total_chars: " . ($res->{total_chars} // 0)
        . " / eof: " . ($res->{eof} ? 'true' : 'false') . "\n\n";
    print ($res->{content} // '');
    print "\n";
    exit 0;
}

sub parse_timestamps_arg {
    my ($raw) = @_;
    return [] if !defined $raw || $raw !~ /\S/;
    my @ts;
    for my $part (split /,/, $raw) {
        $part =~ s/^\s+|\s+\z//g;
        next if $part eq '';
        my $sec;
        if ($part =~ /^(\d+):(\d{1,2}):(\d{1,2}(?:\.\d+)?)$/) {
            $sec = $1 * 3600 + $2 * 60 + $3;
        } elsif ($part =~ /^(\d+):(\d{1,2}(?:\.\d+)?)$/) {
            $sec = $1 * 60 + $2;
        } elsif ($part =~ /^\d+(?:\.\d+)?$/) {
            $sec = 0 + $part;
        } else {
            die "Invalid timestamp value: $part\n";
        }
        push @ts, $sec;
        last if @ts >= 12;
    }
    return \@ts;
}

sub write_frames_bundle {
    my ($res, $out_dir) = @_;
    die "Invalid out_dir\n" if !defined $out_dir || $out_dir eq '' || $out_dir =~ /(?:^|\/)\.\.(?:\/|$)/;
    $out_dir =~ s{/+$}{};
    make_path($out_dir) unless -d $out_dir;

    if (opendir my $dh, $out_dir) {
        while (my $e = readdir $dh) {
            if ($e =~ /^f\d{2}_[A-Za-z0-9_-]+\.jpg$/ || $e eq 'grid.jpg' || $e eq 'manifest.json') {
                unlink "$out_dir/$e";
            }
        }
        closedir $dh;
    }

    my @manifest_frames;
    my $frames_ref = $res->{frames} // [];
    for my $fr (@{$frames_ref}) {
        my $fname = $fr->{filename} // '';
        die "Unsafe frame filename from sidecar\n" if $fname !~ /^[A-Za-z0-9][A-Za-z0-9._-]{0,80}\.jpg$/;
        my $b64 = $fr->{jpeg_base64} // '';
        my $bytes = decode_base64($b64);
        my $fpath = "$out_dir/$fname";
        open my $fh, '>:raw', $fpath or die "Failed to write $fpath: $!\n";
        print {$fh} $bytes;
        close $fh;
        push @manifest_frames, {
            index => int($fr->{index} // 0),
            filename => $fname,
            path => $fpath,
            timestamp_sec => $fr->{timestamp_sec} // 0,
            timestamp_str => $fr->{timestamp_str} // '00:00',
            width => int($fr->{width} // 0),
            height => int($fr->{height} // 0),
            bytes => length($bytes),
        };
    }

    my $grid_path = '';
    my $grid_bytes = 0;
    if (ref($res->{grid}) eq 'HASH' && ($res->{grid}{jpeg_base64} // '') ne '') {
        my $graw = decode_base64($res->{grid}{jpeg_base64});
        $grid_path = "$out_dir/grid.jpg";
        $grid_bytes = length($graw);
        open my $gfh, '>:raw', $grid_path or die "Failed to write $grid_path: $!\n";
        print {$gfh} $graw;
        close $gfh;
    }

    my $manifest = {
        source_type => $res->{source_type} // '',
        mode => $res->{mode} // '',
        title => $res->{title} // '',
        uploader => $res->{uploader} // '',
        webpage_url => $res->{webpage_url} // '',
        duration_seconds => $res->{duration_seconds} // 0,
        out_dir => $out_dir,
        grid_path => $grid_path,
        frame_count => scalar(@manifest_frames),
        frames => \@manifest_frames,
    };
    my $manifest_path = "$out_dir/manifest.json";
    open my $mfh, '>:raw', $manifest_path or die "Failed to write $manifest_path: $!\n";
    print {$mfh} $json->encode($manifest) . "\n";
    close $mfh;

    my $dur_str = format_duration($res->{duration_seconds});
    print "mode: " . ($res->{mode} // '') . "\n";
    print "title: " . ($res->{title} // '') . "\n" if ($res->{title} // '') ne '';
    print "uploader: " . ($res->{uploader} // '') . "\n" if ($res->{uploader} // '') ne '';
    print "url: " . ($res->{webpage_url} // '') . "\n" if ($res->{webpage_url} // '') ne '';
    print "duration: $dur_str (" . ($res->{duration_seconds} // 0) . "s)\n" if ($res->{duration_seconds} // 0) > 0;
    print "out_dir: $out_dir\n";
    print "grid: $grid_path ($grid_bytes bytes)\n" if $grid_path ne '';
    print "manifest: $manifest_path\n";
    print "frame_count: " . scalar(@manifest_frames) . "\n";
    print "frames:\n";
    for my $mf (@manifest_frames) {
        printf "  #%d [%s] %s (%dx%d, %d bytes)\n",
            $mf->{index}, $mf->{timestamp_str}, $mf->{path}, $mf->{width}, $mf->{height}, $mf->{bytes};
    }
}

if ($mode eq 'frames-url') {
    my ($opts, $pos) = parse_opts(\@ARGV, {
        max_frames => 8,
        timestamps => '',
        out_dir => '/workspace/.tg_media/frames',
    });
    my $raw_url = @{$pos} ? shift @{$pos} : do { local $/; <STDIN> // '' };
    $raw_url =~ s/^\s+|\s+\z//g;
    die "usage: asr_client.pl frames-url [--max-frames 8] [--timestamps 15,60] [--out-dir PATH] URL\n"
        if $raw_url !~ m{^https?://[^\s]+$} || length($raw_url) > 2048;
    my $mf = $opts->{max_frames} < 1 ? 1 : ($opts->{max_frames} > 12 ? 12 : $opts->{max_frames});
    my $ts_arr = parse_timestamps_arg($opts->{timestamps});

    my $payload = $json->encode({
        url => $raw_url,
        max_frames => $mf,
        timestamps => $ts_arr,
    });
    my ($code, $res) = unix_http('POST', '/frames/url', 'application/json', $payload, 180);
    fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH' || !$res->{ok};
    write_frames_bundle($res, $opts->{out_dir});
    exit 0;
}

if ($mode eq 'frames-file') {
    my ($opts, $pos) = parse_opts(\@ARGV, {
        max_frames => 8,
        timestamps => '',
        out_dir => '/workspace/.tg_media/frames',
    });
    my $file_path = shift @{$pos} // usage();
    die "File does not exist or is unreadable: $file_path\n" if !-f $file_path || !-r $file_path;
    my $size = -s $file_path;
    die "File exceeds 120MB frame extraction limit\n" if $size > 120 * 1024 * 1024;
    my $mf = $opts->{max_frames} < 1 ? 1 : ($opts->{max_frames} > 12 ? 12 : $opts->{max_frames});

    open my $fh, '<:raw', $file_path or die "Cannot open $file_path: $!\n";
    local $/;
    my $file_bytes = <$fh>;
    close $fh;

    my $base = $file_path;
    $base =~ s{^.*/}{};
    $base =~ s/[^A-Za-z0-9._-]/_/g;
    $base = 'video.mp4' if $base eq '';

    my $boundary = '----GotFramesBoundary' . time() . int(rand(1000000));
    my $body = "--$boundary\r\n"
             . "Content-Disposition: form-data; name=\"max_frames\"\r\n\r\n"
             . $mf . "\r\n"
             . "--$boundary\r\n"
             . "Content-Disposition: form-data; name=\"timestamps\"\r\n\r\n"
             . ($opts->{timestamps} // '') . "\r\n"
             . "--$boundary\r\n"
             . "Content-Disposition: form-data; name=\"file\"; filename=\"$base\"\r\n"
             . "Content-Type: application/octet-stream\r\n\r\n"
             . $file_bytes . "\r\n"
             . "--$boundary--\r\n";

    my ($code, $res) = unix_http('POST', '/frames/file', "multipart/form-data; boundary=$boundary", $body, 180);
    fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH' || !$res->{ok};
    write_frames_bundle($res, $opts->{out_dir});
    exit 0;
}

sub validate_download_out_dir {
    my ($out_dir) = @_;
    die "Invalid out_dir\n" if !defined $out_dir || $out_dir eq '' || $out_dir =~ /(?:^|\/)\.\.(?:\/|$)/;
    $out_dir =~ s{/+$}{};
    for my $seg (split m{/}, $out_dir) {
        next if $seg eq '';
        die "Download out_dir must not contain hidden segments starting with '.': $out_dir\n"
            if $seg =~ /^\./;
    }
    return $out_dir;
}

sub get_avail_bytes {
    my ($dir) = @_;
    open my $dfh, '-|', 'df', '-Pk', $dir or return -1;
    my @lines = <$dfh>;
    close $dfh;
    return -1 if @lines < 2;
    my @cols = split /\s+/, $lines[-1];
    return -1 if @cols < 4 || $cols[3] !~ /^\d+$/;
    return int($cols[3]) * 1024;
}

sub gc_and_check_download_space {
    my ($out_dir, $ttl_sec, $incoming_bytes) = @_;
    make_path($out_dir) unless -d $out_dir;

    my $now = time();
    my $min_free_mb = defined $ENV{MEDIA_DOWNLOAD_MIN_FREE_MB} ? int($ENV{MEDIA_DOWNLOAD_MIN_FREE_MB}) : 64;
    $min_free_mb = 0 if $min_free_mb < 0;
    my $min_free_bytes = $min_free_mb * 1024 * 1024;
    my $max_dir_bytes = 150 * 1024 * 1024;

    my @entries;
    my $dir_total = 0;
    if (opendir my $dh, $out_dir) {
        while (my $e = readdir $dh) {
            next if $e eq '.' || $e eq '..';
            my $p = "$out_dir/$e";
            next if -l $p || !-f $p;
            my @st = lstat($p);
            next unless @st;
            my $sz = $st[7] // 0;
            my $mt = $st[9] // $now;
            if (($now - $mt) > $ttl_sec || ($e =~ /\.part$/ && ($now - $mt) > 600)) {
                unlink $p;
                next;
            }
            $dir_total += $sz;
            push @entries, { path => $p, size => $sz, mtime => $mt };
        }
        closedir $dh;
    }

    return if $incoming_bytes <= 0;

    my $avail = get_avail_bytes($out_dir);
    @entries = sort { $a->{mtime} <=> $b->{mtime} } @entries;

    while (@entries && (
        ($avail >= 0 && ($avail - $incoming_bytes) < $min_free_bytes)
        || ($dir_total + $incoming_bytes) > $max_dir_bytes
    )) {
        my $victim = shift @entries;
        if (unlink $victim->{path}) {
            $dir_total -= $victim->{size};
            $avail += $victim->{size} if $avail >= 0;
        }
    }

    $avail = get_avail_bytes($out_dir);
    if ($avail >= 0 && ($avail - $incoming_bytes) < $min_free_bytes) {
        my $av_mb = sprintf('%.1f', $avail / 1048576);
        my $in_mb = sprintf('%.1f', $incoming_bytes / 1048576);
        die "Media ASR error (ERR_WORKSPACE_NO_SPACE): Insufficient free space in workspace after GC (avail=${av_mb} MiB, need=${in_mb} MiB + ${min_free_mb} MiB reserve)\n";
    }
}

sub unix_http_to_file {
    my ($path, $dest_path, $max_bytes, $expected_sha, $timeout_sec) = @_;
    $timeout_sec //= 180;

    $SIG{ALRM} = sub { die "Media ASR download stream timed out\n" };
    alarm $timeout_sec;

    my $sock = IO::Socket::UNIX->new(
        Type => SOCK_STREAM,
        Peer => $socket_path,
    ) or die "Media ASR sidecar socket is unavailable\n";
    binmode $sock;

    my $req = "GET $path HTTP/1.1\r\n"
            . "Host: localhost\r\n"
            . "Connection: close\r\n\r\n";
    print {$sock} $req or die "Failed to write download request headers\n";

    my $buf = '';
    my $hdr_end = -1;
    while ($hdr_end < 0) {
        my $chunk;
        my $n = sysread($sock, $chunk, 8192);
        die "Unexpected EOF while reading response headers\n" if !defined $n || $n == 0;
        $buf .= $chunk;
        $hdr_end = index($buf, "\r\n\r\n");
        die "Response headers too large\n" if length($buf) > 65536;
    }

    my $head = substr($buf, 0, $hdr_end);
    my $rest = substr($buf, $hdr_end + 4);

    my @hlines = split /\r\n/, $head;
    my $status_line = shift @hlines // '';
    my ($status_code) = ($status_line =~ m{^HTTP/\d+\.\d+\s+(\d+)});
    $status_code = int($status_code // 0);

    my %headers;
    for my $hl (@hlines) {
        if ($hl =~ /^([^:]+):\s*(.*)$/) {
            $headers{lc($1)} = $2;
        }
    }

    if ($status_code != 200) {
        while (length($rest) < 65536) {
            my $c;
            my $n = sysread($sock, $c, 8192);
            last if !defined $n || $n == 0;
            $rest .= $c;
        }
        close $sock;
        alarm 0;
        my $parsed = eval { $json->decode($rest) };
        fail_api($status_code, $parsed);
    }

    my $part_path = "$dest_path.part";
    open my $out_fh, '>:raw', $part_path or die "Failed to open $part_path for writing: $!\n";
    my $sha = Digest::SHA->new(256);
    my $written = 0;

    my $write_bytes = sub {
        my ($data) = @_;
        return if !defined $data || length($data) == 0;
        $written += length($data);
        if ($written > $max_bytes) {
            close $out_fh;
            unlink $part_path;
            close $sock;
            alarm 0;
            die "Media ASR error (ERR_FILE_TOO_LARGE): Streamed file exceeded 50 MiB limit\n";
        }
        $sha->add($data);
        print {$out_fh} $data or do {
            my $err = $!;
            close $out_fh;
            unlink $part_path;
            close $sock;
            alarm 0;
            die "Failed writing $part_path: $err\n";
        };
    };

    if (($headers{'transfer-encoding'} // '') =~ /chunked/i) {
        my $cbuf = $rest;
        while (1) {
            while (index($cbuf, "\r\n") < 0) {
                my $c;
                my $n = sysread($sock, $c, 65536);
                last if !defined $n || $n == 0;
                $cbuf .= $c;
            }
            my $crlf = index($cbuf, "\r\n");
            last if $crlf < 0;
            my $hex = substr($cbuf, 0, $crlf);
            $hex =~ s/;.*$//;
            my $chunk_len = hex($hex);
            $cbuf = substr($cbuf, $crlf + 2);
            last if $chunk_len == 0;

            my $rem = $chunk_len;
            while ($rem > 0) {
                if (length($cbuf) == 0) {
                    my $c;
                    my $n = sysread($sock, $c, ($rem < 65536 ? $rem : 65536));
                    die "Unexpected EOF inside chunked download stream\n" if !defined $n || $n == 0;
                    $cbuf .= $c;
                }
                my $take = length($cbuf) < $rem ? length($cbuf) : $rem;
                $write_bytes->(substr($cbuf, 0, $take));
                $cbuf = substr($cbuf, $take);
                $rem -= $take;
            }
            while (length($cbuf) < 2) {
                my $c;
                my $n = sysread($sock, $c, 2 - length($cbuf));
                last if !defined $n || $n == 0;
                $cbuf .= $c;
            }
            $cbuf = substr($cbuf, 2) if length($cbuf) >= 2;
        }
    } else {
        $write_bytes->($rest) if length($rest) > 0;
        while (1) {
            my $c;
            my $n = sysread($sock, $c, 65536);
            last if !defined $n || $n == 0;
            $write_bytes->($c);
        }
    }

    close $out_fh;
    close $sock;
    alarm 0;

    my $actual_sha = $sha->hexdigest;
    my $hdr_sha = $headers{'x-file-sha256'} // $expected_sha // '';
    if ($hdr_sha ne '' && lc($actual_sha) ne lc($hdr_sha)) {
        unlink $part_path;
        die "Media ASR error (ERR_CHECKSUM_MISMATCH): SHA-256 verification failed\n";
    }
    rename($part_path, $dest_path) or do {
        my $err = $!;
        unlink $part_path;
        die "Failed to finalize $dest_path: $err\n";
    };
    return ($written, $actual_sha);
}

sub finalize_download_job {
    my ($dj, $opts) = @_;
    my $status = $dj->{status} // 'unknown';
    my $job_id = $dj->{job_id} // '';

    if ($status eq 'failed') {
        my $ec = $dj->{error_code} // 'ERR_DOWNLOAD_FAILED';
        my $em = $dj->{error_message} // 'Media download failed';
        die "Media ASR error ($ec): $em\n";
    }
    if ($status ne 'ready') {
        print $json_text->encode({
            job_id => $job_id,
            status => $status,
            stage => $dj->{stage} // '',
            mode => $dj->{mode} // '',
            title => $dj->{title} // '',
            elapsed_seconds => $dj->{elapsed_seconds} // 0,
            next_command => "perl /skills/media-asr/asr_client.pl download-wait $job_id --wait 85 --ttl $opts->{ttl} --out-dir $opts->{out_dir}",
        }) . "\n";
        return;
    }

    my $out_dir = validate_download_out_dir($opts->{out_dir});
    my $safe_fn = $dj->{safe_filename} // '';
    die "Unsafe filename from sidecar\n" if $safe_fn !~ /^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$/;
    my $size_bytes = int($dj->{size_bytes} // 0);
    my $max_bytes = int($dj->{max_bytes} // 52428800);
    $max_bytes = 52428800 if $max_bytes > 52428800 || $max_bytes <= 0;
    if ($size_bytes > $max_bytes) {
        eval { unix_http('DELETE', "/v1/downloads/$job_id", undef, '', 10) };
        die "Media ASR error (ERR_FILE_TOO_LARGE): File exceeds 50 MiB limit\n";
    }

    eval { gc_and_check_download_space($out_dir, $opts->{ttl}, $size_bytes) };
    if ($@) {
        my $err = $@;
        eval { unix_http('DELETE', "/v1/downloads/$job_id", undef, '', 10) };
        die $err;
    }

    my $dest_path = "$out_dir/$safe_fn";
    my ($written, $sha256) = unix_http_to_file(
        "/v1/downloads/$job_id/file",
        $dest_path,
        $max_bytes,
        $dj->{sha256} // '',
        180,
    );

    my $expires_epoch = time() + $opts->{ttl};
    my $expires_at = strftime('%Y-%m-%dT%H:%M:%SZ', gmtime($expires_epoch));

    print $json_text->encode({
        ok => JSON::PP::true,
        job_id => $job_id,
        status => 'saved',
        mode => $dj->{mode} // '',
        title => $dj->{title} // '',
        uploader => $dj->{uploader} // '',
        webpage_url => $dj->{webpage_url} // '',
        duration_seconds => $dj->{duration_seconds} // 0,
        ext => $dj->{ext} // '',
        mime => $dj->{mime} // '',
        path => $dest_path,
        safe_filename => $safe_fn,
        suggested_filename => $dj->{suggested_filename} // $safe_fn,
        size_bytes => $written,
        sha256 => $sha256,
        ttl_seconds => $opts->{ttl},
        expires_at => $expires_at,
    }) . "\n";
}

if ($mode eq 'download-url') {
    my ($opts, $pos) = parse_opts(\@ARGV, {
        mode => 'video',
        wait => 85,
        ttl => 1800,
        out_dir => '/workspace/media_downloads',
    });
    my $raw_url = @{$pos} ? shift @{$pos} : do { local $/; <STDIN> // '' };
    $raw_url =~ s/^\s+|\s+\z//g;
    die "usage: asr_client.pl download-url [--mode video|audio] [--wait 85] [--ttl 1800] [--out-dir PATH] URL\n"
        if $raw_url !~ m{^https?://[^\s]+$} || length($raw_url) > 2048;
    die "Invalid --mode (expected audio or video)\n" if $opts->{mode} ne 'audio' && $opts->{mode} ne 'video';
    $opts->{wait} = 95 if $opts->{wait} > 95;
    $opts->{wait} = 0  if $opts->{wait} < 0;
    $opts->{ttl}  = 1800 if $opts->{ttl} <= 0;
    $opts->{out_dir} = validate_download_out_dir($opts->{out_dir});

    # Passive GC before submitting download
    gc_and_check_download_space($opts->{out_dir}, $opts->{ttl}, 0);

    my $payload = $json->encode({
        url => $raw_url,
        mode => $opts->{mode},
        wait_seconds => $opts->{wait},
    });
    my ($code, $res) = unix_http('POST', '/v1/downloads/url', 'application/json', $payload, $opts->{wait} + 25);
    fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH';
    finalize_download_job($res, $opts);
    exit 0;
}

if ($mode eq 'download-wait') {
    my ($opts, $pos) = parse_opts(\@ARGV, {
        wait => 85,
        ttl => 1800,
        out_dir => '/workspace/media_downloads',
    });
    my $job_id = shift @{$pos} // usage();
    die "Invalid job_id\n" if $job_id !~ /^[a-f0-9]{6,32}$/;
    $opts->{wait} = 95 if $opts->{wait} > 95;
    $opts->{wait} = 0  if $opts->{wait} < 0;
    $opts->{ttl}  = 1800 if $opts->{ttl} <= 0;
    $opts->{out_dir} = validate_download_out_dir($opts->{out_dir});

    my ($code, $res) = unix_http('GET', "/v1/downloads/$job_id?wait_seconds=$opts->{wait}", undef, '', $opts->{wait} + 25);
    fail_api($code, $res) if $code != 200 || ref($res) ne 'HASH';
    finalize_download_job($res, $opts);
    exit 0;
}

usage();
