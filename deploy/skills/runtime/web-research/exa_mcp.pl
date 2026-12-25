#!/usr/bin/perl
use strict;
use warnings;
use Encode qw(decode FB_CROAK);
use IO::Socket::UNIX;
use JSON::PP;
use Socket qw(SOCK_STREAM);

my $socket_path = $ENV{EXA_MCP_SOCKET_PATH}
    // '/skills/web-research/.exa-mcp/exa.sock';
my $json = JSON::PP->new->utf8->canonical;
my $mode = shift @ARGV // '';
my ($tool, $arguments);

if ($mode eq 'search') {
    my $raw_query = @ARGV ? join(' ', @ARGV) : do { local $/; <STDIN> // '' };
    my $query = decode('UTF-8', $raw_query, FB_CROAK);
    die "usage: exa_mcp.pl search QUERY\n" if $query !~ /\S/ || length($query) > 2000;
    $tool = 'web_search_exa';
    $arguments = { query => $query, numResults => 5 };
} elsif ($mode eq 'fetch') {
    my $url = @ARGV ? shift @ARGV : do { local $/; <STDIN> // '' };
    $url =~ s/\s+\z//;
    die "usage: exa_mcp.pl fetch HTTPS_URL\n"
        if @ARGV || $url !~ m{^https?://[^\s]+$} || length($url) > 2048;
    $tool = 'web_fetch_exa';
    $arguments = { urls => [$url], maxCharacters => 6000 };
} elsif ($mode eq 'probe' && !@ARGV) {
    # Operator check: validates MCP initialization and tool discovery without using Exa API.
} else {
    die "usage: exa_mcp.pl search QUERY | fetch HTTPS_URL | probe\n";
}

binmode STDOUT, ':encoding(UTF-8)';
binmode STDERR, ':encoding(UTF-8)';
$SIG{ALRM} = sub { die "Exa MCP request timed out\n" };
alarm 30;

my $initialize = mcp_request({
    jsonrpc => '2.0',
    id => 1,
    method => 'initialize',
    params => {
        protocolVersion => '2025-06-18',
        capabilities => {},
        clientInfo => { name => 'got-runtime-exa-skill', version => '1.0' },
    },
}, undef);
die "Exa MCP initialization failed\n" if !exists $initialize->{message}{result};
my $session = $initialize->{headers}{'mcp-session-id'};

mcp_request({ jsonrpc => '2.0', method => 'notifications/initialized' }, $session);

if ($mode eq 'probe') {
    my $listed = mcp_request({
        jsonrpc => '2.0', id => 2, method => 'tools/list', params => {},
    }, $session)->{message};
    die "Exa MCP tool discovery failed\n" if !$listed || $listed->{error};
    my @names = map { $_->{name} } @{ $listed->{result}{tools} // [] };
    print join("\n", @names), "\n";
    exit 0;
}

my $result = mcp_request({
    jsonrpc => '2.0',
    id => 2,
    method => 'tools/call',
    params => { name => $tool, arguments => $arguments },
}, $session)->{message};

die "Exa MCP returned a tool error\n" if !$result || $result->{error};
my $payload = $result->{result};
die "Exa MCP returned a tool error\n" if !$payload || $payload->{isError};

my @parts = map { $_->{text} }
    grep { ($_->{type} // '') eq 'text' && defined $_->{text} }
    @{ $payload->{content} // [] };
die "Exa MCP returned no text\n" if !@parts;
my $output = join("\n\n", @parts);
if (length($output) > 11000) {
    $output = substr($output, 0, 11000) . "\n[Result truncated]";
}
print $output, "\n";

sub mcp_request {
    my ($message, $session_id) = @_;
    my $body = $json->encode($message);
    my $socket = IO::Socket::UNIX->new(
        Type => SOCK_STREAM,
        Peer => $socket_path,
    ) or die "Exa MCP socket is unavailable\n";
    binmode $socket;

    my $headers = "POST /mcp HTTP/1.1\r\n"
        . "Host: localhost\r\n"
        . "Content-Type: application/json\r\n"
        . "Accept: application/json, text/event-stream\r\n"
        . "MCP-Protocol-Version: 2025-06-18\r\n"
        . "Content-Length: " . length($body) . "\r\n"
        . "Connection: close\r\n";
    $headers .= "Mcp-Session-Id: $session_id\r\n" if defined $session_id;
    my $request = $headers . "\r\n" . $body;
    while (length $request) {
        my $written = syswrite($socket, $request);
        die "Exa MCP request write failed\n" if !defined $written || $written == 0;
        substr($request, 0, $written, '');
    }

    my $raw = '';
    while (1) {
        my $count = sysread($socket, my $chunk, 32768);
        die "Exa MCP response read failed\n" if !defined $count;
        last if $count == 0;
        $raw .= $chunk;
        die "Exa MCP response exceeds 2 MiB\n" if length($raw) > 2_097_152;
    }
    close $socket;
    my ($head, $response_body) = split(/\r\n\r\n/, $raw, 2);
    die "Exa MCP returned malformed HTTP\n" if !defined $response_body;
    my ($status) = $head =~ m{^HTTP/1\.[01] (\d{3})};
    die "Exa MCP returned malformed HTTP\n" if !defined $status;
    die "Exa MCP returned HTTP $status\n" if $status != 200 && $status != 202;

    my %response_headers;
    for my $line (split /\r\n/, $head) {
        my ($name, $value) = split /:\s*/, $line, 2;
        $response_headers{lc $name} = $value if defined $value;
    }
    if (($response_headers{'transfer-encoding'} // '') =~ /chunked/i) {
        $response_body = decode_chunked($response_body);
    }
    if (($response_headers{'content-type'} // '') =~ m{text/event-stream}i) {
        my @data = $response_body =~ /^data:\s*(.+)$/mg;
        $response_body = $data[-1] // '';
    }
    my $decoded = length($response_body) ? eval { $json->decode($response_body) } : undef;
    die "Exa MCP returned malformed JSON\n" if length($response_body) && $@;
    return { headers => \%response_headers, message => $decoded };
}

sub decode_chunked {
    my ($wire) = @_;
    my $decoded = '';
    while (1) {
        my $line_end = index($wire, "\r\n");
        die "Exa MCP returned malformed chunks\n" if $line_end < 0;
        my $line = substr($wire, 0, $line_end, '');
        substr($wire, 0, 2, '');
        my ($hex) = $line =~ /^([0-9a-fA-F]+)/;
        die "Exa MCP returned malformed chunks\n" if !defined $hex;
        my $size = hex($hex);
        last if $size == 0;
        die "Exa MCP returned malformed chunks\n"
            if length($wire) < $size + 2 || substr($wire, $size, 2) ne "\r\n";
        $decoded .= substr($wire, 0, $size, '');
        substr($wire, 0, 2, '');
    }
    return $decoded;
}
