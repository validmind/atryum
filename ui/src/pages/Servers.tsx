/* eslint-disable react/jsx-no-bind */
/* eslint-disable react-hooks/exhaustive-deps */
import React, { useEffect, useState } from 'react';
import ResizablePanels from '../components/ResizablePanels';
import {
  Alert,
  AlertDescription,
  AlertIcon,
  AlertTitle,
  Badge,
  Box,
  Button,
  Checkbox,
  CloseButton,
  Flex,
  FormControl,
  FormLabel,
  HStack,
  Icon,
  IconButton,
  Input,
  InputGroup,
  InputRightElement,
  NumberDecrementStepper,
  NumberIncrementStepper,
  NumberInput,
  NumberInputField,
  NumberInputStepper,
  Select,
  Spinner,
  Stack,
  Table,
  Tbody,
  Td,
  Text,
  Textarea,
  Th,
  Thead,
  Tooltip,
  Tr,
  useClipboard,
  VStack,
} from '@chakra-ui/react';
import {
  CheckIcon,
  CircleStackIcon,
  ClipboardDocumentIcon,
} from '@heroicons/react/24/outline';

import { ContentPageTitle } from '../components/Layout';
import {
  useServers,
  useCreateServer,
  useUpdateServer,
  useRemoveServer,
  useTestServer,
  useStartConnect,
  useConnectStatus,
} from '../hooks/useServers';
import {
  type AuthHeader,
  type AuthStatus,
  type ConnectionStatus,
  type Server,
  type ServerInput,
  type ServerMode,
  apiErrorMessage,
} from '../api/AtryumAPI';

const CONNECTION_COLOR: Record<ConnectionStatus, string> = {
  ready: 'green',
  unreachable: 'red',
  unknown: 'gray',
};

const AUTH_COLOR: Record<AuthStatus, string> = {
  ok: 'green',
  missing_credentials: 'red',
  invalid: 'red',
  not_tested: 'gray',
  reauth_needed: 'orange',
};

const EMPTY_FORM: ServerInput = {
  name: '',
  mode: 'http',
  base_url: '',
  timeout_seconds: 30,
  auth_token: '',
  auth_headers: [],
  command: '',
  args: [],
  env: {},
  enabled: true,
  oauth_client_id: '',
  oauth_client_secret: '',
  oauth_authorize_url: '',
  oauth_token_url: '',
  oauth_scopes: '',
};

// urlOrigin returns scheme://host:port (default port filled in), or '' when
// the value isn't a URL yet.
const urlOrigin = (raw: string): string => {
  try {
    const u = new URL(raw.trim());
    const port = u.port || (u.protocol === 'https:' ? '443' : u.protocol === 'http:' ? '80' : '');
    return `${u.protocol}//${u.hostname.toLowerCase()}:${port}`;
  } catch {
    return '';
  }
};

// sameArgs reports whether the Args text parses to the stored args.
const sameArgs = (text: string, stored: string[]): boolean => {
  try {
    return JSON.stringify(JSON.parse(text)) === JSON.stringify(stored);
  } catch {
    return false;
  }
};

// headerKey is how the server matches a stored header value to a header row:
// by trimmed, case-insensitive name. A value stays with the name it was saved
// under, so renaming a header leaves its stored value behind.
export const headerKey = (name: string): string => name.trim().toLowerCase();

// storedHeaderKeys returns the header names the server holds a value for.
export const storedHeaderKeys = (server?: Server): Set<string> =>
  new Set(
    (server?.auth_headers ?? []).filter((h) => h.has_value).map((h) => headerKey(h.name)),
  );

// isRenamedWithoutValue reports a row that was loaded with a stored value,
// has since been renamed, and has no new value typed in. Saved as it is, the
// server would drop the header and the stored value with it.
export const isRenamedWithoutValue = (header: AuthHeader, stored: Set<string>): boolean =>
  !!header.has_value &&
  !!header.name.trim() &&
  !header.value.trim() &&
  !stored.has(headerKey(header.name));

// headersToSave keeps the rows that have a name and either a typed value or
// a value stored under that name (sent blank, which keeps it).
export const headersToSave = (
  headers: AuthHeader[],
  stored: Set<string>,
): Array<{ name: string; value: string }> =>
  headers
    .filter((h) => h.name.trim() && (h.value.trim() || stored.has(headerKey(h.name))))
    .map(({ name, value }) => ({ name, value }));

// clientSecretMoved reports whether a stored pre-shared OAuth client secret
// has to be entered again: the server refuses a blank one once the base URL
// host or the token URL host changes.
export const clientSecretMoved = (
  server: Server | undefined,
  tokenUrl: string,
  hostChanged: boolean,
): boolean => {
  if (!server?.has_oauth_client_secret || server.oauth_client_registration !== 'preshared') {
    return false;
  }
  const stored = (server.oauth_token_url ?? '').trim();
  const next = tokenUrl.trim();
  const tokenUrlChanged = !!next && !!stored && urlOrigin(next) !== urlOrigin(stored);
  return hostChanged || tokenUrlChanged;
};

const serverToInput = (s: Server): ServerInput => ({
  name: s.name,
  mode: s.mode,
  base_url: s.base_url ?? '',
  timeout_seconds: s.timeout_seconds ?? 30,
  // Secrets are write-only: the API never returns them, so the form starts
  // blank and an empty value on save keeps the stored one.
  auth_token: '',
  clear_auth_token: false,
  auth_headers: (s.auth_headers ?? []).map((h) => ({ ...h, value: '' })),
  command: s.command ?? '',
  args: s.args ?? [],
  env: s.env ?? {},
  enabled: s.enabled,
  oauth_client_id: s.oauth_client_id ?? '',
  oauth_client_secret: '',
  oauth_authorize_url: s.oauth_authorize_url ?? '',
  oauth_token_url: s.oauth_token_url ?? '',
  oauth_scopes: s.oauth_scopes ?? '',
});

const endpointLabel = (server: Server): string => {
  const endpoint = server.endpoint_url || (server.endpoint_slug ? `/mcp/${server.endpoint_slug}` : '');
  if (endpoint.startsWith('/') && typeof window !== 'undefined') {
    return `${window.location.origin}${endpoint}`;
  }
  return endpoint;
};

const Servers: React.FC = () => {
  const [showDisabled, setShowDisabled] = useState(true);
  const [selectedName, setSelectedName] = useState<string | null>(null);
  const [isCreating, setIsCreating] = useState(false);
  const [form, setForm] = useState<ServerInput>(EMPTY_FORM);
  const [argsText, setArgsText] = useState('[]');
  const [envText, setEnvText] = useState('{}');
  const [statusMsg, setStatusMsg] = useState<{ text: string; isError: boolean } | null>(null);
  const [connectPolling, setConnectPolling] = useState(false);
  const [useDefaultScopes, setUseDefaultScopes] = useState(true);

  const { data, isLoading, refetch } = useServers(showDisabled);
  const createServer = useCreateServer();
  const updateServer = useUpdateServer();
  const removeServer = useRemoveServer();
  const testServer = useTestServer();
  const startConnect = useStartConnect();

  useConnectStatus(selectedName, connectPolling, (result) => {
    setConnectPolling(false);
    setStatusMsg({
      text:
        result.message ??
        (result.status === 'succeeded'
          ? 'OAuth connect completed.'
          : 'OAuth connect failed.'),
      isError: result.status === 'failed',
    });
  });

  const servers = data?.items ?? [];
  const currentServer = servers.find((s) => s.name === selectedName);
  // A header row keeps a stored value only while its name still matches one
  // of these.
  const storedHeaders = storedHeaderKeys(currentServer);

  const loadServer = (server: Server) => {
    setSelectedName(server.name);
    setIsCreating(false);
    const input = serverToInput(server);
    setForm(input);
    setArgsText(JSON.stringify(input.args ?? [], null, 2));
    setEnvText(JSON.stringify(input.env ?? {}, null, 2));
    setUseDefaultScopes(!(input.oauth_scopes ?? '').trim());
    setStatusMsg(null);
  };

  const startNew = () => {
    setSelectedName(null);
    setIsCreating(true);
    setForm(EMPTY_FORM);
    setArgsText('[]');
    setEnvText('{}');
    setUseDefaultScopes(true);
    setStatusMsg({ text: 'Fill in the fields below to create a new server.', isError: false });
  };

  const closeDetail = () => {
    setSelectedName(null);
    setIsCreating(false);
    setStatusMsg(null);
  };

  useEffect(() => {
    if (!selectedName && !isCreating && servers.length > 0) {
      loadServer(servers[0]);
    }
  }, [servers.length]);

  const parseArgs = (): string[] => {
    try {
      const parsed = JSON.parse(argsText);
      if (!Array.isArray(parsed)) throw new Error('Args must be a JSON array.');
      return parsed;
    } catch {
      throw new Error('Args must be a valid JSON array.');
    }
  };

  const parseEnv = (): Record<string, string> => {
    try {
      const parsed = JSON.parse(envText);
      if (parsed === null || Array.isArray(parsed) || typeof parsed !== 'object')
        throw new Error('Env must be a JSON object.');
      return parsed;
    } catch {
      throw new Error('Env must be a valid JSON object.');
    }
  };

  // Drop typed secrets from form state once saved; the response says which
  // ones are now stored.
  const clearSecretFields = (saved: Server) => {
    setForm((f) => ({
      ...f,
      auth_token: '',
      clear_auth_token: false,
      auth_headers: (saved.auth_headers ?? []).map((h) => ({ ...h, value: '' })),
    }));
    setEnvText(JSON.stringify(saved.env ?? {}, null, 2));
  };

  const handleSave = async () => {
    try {
      if (form.mode === 'http') {
        const renamed = (form.auth_headers ?? []).find((h) =>
          isRenamedWithoutValue(h, storedHeaders),
        );
        if (renamed) {
          throw new Error(
            `Enter a value for header "${renamed.name.trim()}". A stored value stays with the header name it was saved under, so it does not follow a rename.`,
          );
        }
      }
      const payload: ServerInput = {
        ...form,
        args: form.mode === 'stdio' ? parseArgs() : [],
        env: form.mode === 'stdio' ? parseEnv() : {},
        auth_headers:
          form.mode === 'http' ? headersToSave(form.auth_headers ?? [], storedHeaders) : [],
      };
      if (isCreating) {
        const saved = await createServer.mutateAsync(payload);
        clearSecretFields(saved);
        setSelectedName(saved.name);
        setIsCreating(false);
        const endpoint = endpointLabel(saved);
        setStatusMsg({
          text: endpoint
            ? `Created server "${saved.name}". MCP endpoint: ${endpoint}`
            : `Created server "${saved.name}".`,
          isError: false,
        });
      } else {
        const saved = await updateServer.mutateAsync({ name: selectedName!, input: payload });
        clearSecretFields(saved);
        const endpoint = endpointLabel(saved);
        setStatusMsg({
          text: endpoint
            ? `Saved server "${saved.name}". MCP endpoint: ${endpoint}`
            : `Saved server "${saved.name}".`,
          isError: false,
        });
      }
    } catch (err: unknown) {
      setStatusMsg({ text: apiErrorMessage(err, 'Save failed.'), isError: true });
    }
  };

  const handleTest = async () => {
    if (!selectedName) return;
    try {
      const result = await testServer.mutateAsync(selectedName);
      setStatusMsg({ text: result.message, isError: !result.ok });
    } catch (err: unknown) {
      setStatusMsg({ text: apiErrorMessage(err, 'Test failed.'), isError: true });
    }
  };

  const handleToggleEnabled = async () => {
    if (!selectedName) return;
    try {
      const server = servers.find((s) => s.name === selectedName);
      if (!server) return;
      if (server.enabled) {
        await removeServer.mutateAsync({ name: selectedName, disable: true });
        setStatusMsg({ text: `Disabled server "${selectedName}".`, isError: false });
        setForm((f) => ({ ...f, enabled: false }));
      } else {
        await updateServer.mutateAsync({ name: selectedName, input: { ...form, enabled: true } });
        setStatusMsg({ text: `Enabled server "${selectedName}".`, isError: false });
        setForm((f) => ({ ...f, enabled: true }));
      }
    } catch (err: unknown) {
      setStatusMsg({ text: apiErrorMessage(err, 'Toggle failed.'), isError: true });
    }
  };

  const handleConnect = async () => {
    if (!selectedName) return;
    try {
      const result = await startConnect.mutateAsync(selectedName);
      window.open(result.connect_url, '_blank', 'noopener,noreferrer');
      setConnectPolling(true);
      setStatusMsg({ text: 'OAuth flow opened — waiting for completion…', isError: false });
    } catch (err: unknown) {
      setStatusMsg({ text: apiErrorMessage(err, 'Connect failed.'), isError: true });
    }
  };

  const handleDelete = async () => {
    if (!selectedName) return;
    if (!window.confirm(`Delete server "${selectedName}"?`)) return;
    try {
      await removeServer.mutateAsync({ name: selectedName });
      setStatusMsg({ text: `Deleted server "${selectedName}".`, isError: false });
      setSelectedName(null);
      setIsCreating(false);
    } catch (err: unknown) {
      setStatusMsg({ text: apiErrorMessage(err, 'Delete failed.'), isError: true });
    }
  };

  const isBusy =
    createServer.isLoading ||
    updateServer.isLoading ||
    removeServer.isLoading ||
    testServer.isLoading;

  // Stored credentials only work with the host they were saved for: the
  // server refuses to reuse them once the base URL points somewhere else.
  const hostChanged =
    !isCreating &&
    form.mode === 'http' &&
    !!currentServer?.base_url &&
    urlOrigin(form.base_url ?? '') !== urlOrigin(currentServer.base_url);
  // A stdio server's env values likewise stay with the command they were
  // saved for.
  const commandChanged =
    !isCreating &&
    form.mode === 'stdio' &&
    currentServer?.mode === 'stdio' &&
    ((form.command ?? '').trim() !== (currentServer.command ?? '').trim() ||
      !sameArgs(argsText, currentServer.args ?? []));
  const hasStoredEnv = Object.keys(currentServer?.env ?? {}).length > 0;
  // A pre-shared OAuth client secret also stays with its host.
  const secretMoved =
    !isCreating && clientSecretMoved(currentServer, form.oauth_token_url ?? '', hostChanged);
  const hasStoredCredentials =
    !!currentServer?.has_auth_token ||
    (currentServer?.auth_headers ?? []).some((h) => h.has_value) ||
    !!currentServer?.has_oauth_client_secret;
  const { hasCopied, onCopy } = useClipboard(
    currentServer ? endpointLabel(currentServer) : '',
  );

  return (
    <Box h="full" display="flex" flexDirection="column">
      <Stack mb={6}>
        <HStack>
          <Flex width="full" justify="space-between">
            <HStack gap={4} pl={2} color="text.heading">
              <Icon as={CircleStackIcon} boxSize={10} />
              <ContentPageTitle>Servers</ContentPageTitle>
            </HStack>
          </Flex>
        </HStack>
        <Text pl={2} color="text.subtle">
          MCP server connections available to AI agents
        </Text>
      </Stack>

      <Box
        flex={1}
        borderWidth={1}
        borderColor="border.base"
        borderRadius="md"
        overflow="hidden"
        minH={0}
      >
        <ResizablePanels
          initialSplit={0.7}
          minLeft={240}
          minRight={320}
          left={
            <Box display="flex" flexDirection="column" overflow="hidden" h="full">
              <HStack p={3} borderBottomWidth={1} borderColor="border.base" justify="space-between">
                <Button size="sm" variant="primary" onClick={startNew}>
                  New Server
                </Button>
                <HStack gap={3}>
                  <Checkbox
                    size="sm"
                    isChecked={showDisabled}
                    onChange={(e) => setShowDisabled(e.target.checked)}
                  >
                    <Text fontSize="xs">Show disabled</Text>
                  </Checkbox>
                </HStack>
              </HStack>

              <Box flex={1} overflow="auto">
                {isLoading ? (
                  <HStack justify="center" py={8}>
                    <Spinner size="sm" color="brand.base" />
                  </HStack>
                ) : servers.length === 0 ? (
                  <Text p={4} color="text.subtle" fontSize="sm">
                    No servers configured.
                  </Text>
                ) : (
                  <Table size="sm" variant="simple">
                    <Thead position="sticky" top={0} bg="background.table.header" zIndex={1}>
                      <Tr>
                        <Th>Name</Th>
                        <Th>Connection</Th>
                        <Th>Auth</Th>
                      </Tr>
                    </Thead>
                    <Tbody>
                      {servers.map((server) => (
                        <Tr
                          key={server.name}
                          cursor="pointer"
                          opacity={server.enabled ? 1 : 0.5}
                          sx={{
                            '&, &:nth-of-type(odd), &:nth-of-type(even)': {
                              bg: selectedName === server.name ? 'background.table.row.selected' : undefined,
                            },
                            '&:hover, &:nth-of-type(odd):hover, &:nth-of-type(even):hover': {
                              bg: selectedName === server.name
                                ? 'background.table.row.selected'
                                : 'background.table.row.hover',
                            },
                          }}
                          onClick={() => loadServer(server)}
                        >
                          <Td
                            borderLeft="4px solid"
                            borderLeftColor={selectedName === server.name ? 'brand.base' : 'transparent'}
                            pl={selectedName === server.name ? 2 : 3}
                          >
                            <Text fontSize="sm" fontWeight="medium">{server.name}</Text>
                          </Td>
                          <Td>
                            <Badge colorScheme={CONNECTION_COLOR[server.connection_status]} fontSize="2xs">
                              {server.connection_status}
                            </Badge>
                          </Td>
                          <Td>
                            <Badge colorScheme={AUTH_COLOR[server.auth_status]} fontSize="2xs">
                              {server.auth_status}
                            </Badge>
                          </Td>
                        </Tr>
                      ))}
                    </Tbody>
                  </Table>
                )}
              </Box>
            </Box>
          }
          right={
            !selectedName && !isCreating ? null : (
            <Box overflow="auto" p={6} h="full">
                <VStack align="stretch" gap={5} maxW="560px">
                  <Flex justify="space-between" align="center" gap={2}>
                    <Text fontWeight="semibold" fontSize="sm" color="text.subtle" noOfLines={1} flex={1} minW={0}>
                      {isCreating ? 'New Server' : selectedName}
                    </Text>
                    <CloseButton
                      size="sm"
                      flexShrink={0}
                      onClick={closeDetail}
                      aria-label="Close server detail"
                      title="Close"
                    />
                  </Flex>

                  {statusMsg && (
                    <Alert status={statusMsg.isError ? 'error' : 'success'} borderRadius="md" py={2}>
                      <AlertIcon />
                      <AlertDescription fontSize="sm">{statusMsg.text}</AlertDescription>
                    </Alert>
                  )}

                  {currentServer?.credential_error && (
                    <Alert status="error" borderRadius="md" py={2} alignItems="flex-start">
                      <AlertIcon />
                      <Box>
                        <AlertTitle fontSize="sm">Stored credentials can't be read</AlertTitle>
                        <AlertDescription fontSize="sm">
                          {currentServer.credential_error}. Set ATRYUM_ENCRYPTION_KEY to the key they were saved
                          with and restart, or delete this server and create it again.
                        </AlertDescription>
                      </Box>
                    </Alert>
                  )}

                  {currentServer && (
                    <HStack gap={2} flexWrap="wrap">
                      <Badge colorScheme={CONNECTION_COLOR[currentServer.connection_status]}>
                        {currentServer.connection_status}
                      </Badge>
                      <Badge colorScheme={AUTH_COLOR[currentServer.auth_status]}>
                        {currentServer.auth_status}
                      </Badge>
                      {currentServer.oauth_provider_label && (
                        <Badge colorScheme="purple" title={`OAuth strategy: ${currentServer.oauth_provider_label}`}>
                          {currentServer.oauth_provider_label}
                        </Badge>
                      )}
                      {(() => {
                        const reg = currentServer.oauth_client_registration;
                        if (!reg) return null;
                        const labels: Record<string, [string, string]> = {
                          dynamic: ['registered dynamically', 'Client registered via RFC 7591 DCR.'],
                          preshared: ['pre-shared client', 'Credentials configured manually.'],
                          cimd: ['client metadata document', 'Server identifies client via CIMD.'],
                        };
                        const entry = labels[reg];
                        if (!entry) return null;
                        return (
                          <Badge colorScheme="cyan" title={entry[1]}>{entry[0]}</Badge>
                        );
                      })()}
                      {!currentServer.enabled && <Badge colorScheme="gray">disabled</Badge>}
                    </HStack>
                  )}

                  <FormControl isRequired>
                    <FormLabel fontSize="sm">Name</FormLabel>
                    <Input
                      size="sm"
                      value={form.name}
                      isReadOnly={!isCreating}
                      onChange={(e) => setForm((f) => ({ ...f, name: e.target.value }))}
                    />
                  </FormControl>

                  {currentServer && endpointLabel(currentServer) && (
                    <FormControl>
                      <FormLabel fontSize="sm">MCP Endpoint</FormLabel>
                      <InputGroup size="sm">
                        <Input
                          fontFamily="mono"
                          value={endpointLabel(currentServer)}
                          isReadOnly
                          pr="2rem"
                        />
                        <InputRightElement>
                          <Tooltip
                            label={hasCopied ? 'Copied!' : 'Copy'}
                            closeOnClick={false}
                          >
                            <IconButton
                              aria-label={hasCopied ? 'Copied' : 'Copy MCP endpoint'}
                              icon={
                                <Icon
                                  as={hasCopied ? CheckIcon : ClipboardDocumentIcon}
                                  boxSize={4}
                                />
                              }
                              variant="ghost"
                              size="sm"
                              colorScheme={hasCopied ? 'green' : undefined}
                              onClick={onCopy}
                            />
                          </Tooltip>
                        </InputRightElement>
                      </InputGroup>
                    </FormControl>
                  )}

                  <FormControl isRequired>
                    <FormLabel fontSize="sm">Mode</FormLabel>
                    <Select
                      size="sm"
                      value={form.mode}
                      onChange={(e) => setForm((f) => ({ ...f, mode: e.target.value as ServerMode }))}
                    >
                      <option value="http">HTTP</option>
                      <option value="stdio">stdio</option>
                    </Select>
                  </FormControl>

                  {form.mode === 'http' && (
                    <>
                      <FormControl>
                        <FormLabel fontSize="sm">Base URL</FormLabel>
                        <Input
                          size="sm"
                          placeholder="https://example.com/mcp"
                          value={form.base_url ?? ''}
                          onChange={(e) => setForm((f) => ({ ...f, base_url: e.target.value }))}
                        />
                        {hostChanged && hasStoredCredentials && (
                          <Text fontSize="xs" color="orange.600" mt={1}>
                            This is a different host. Stored credentials only work with the host they
                            were saved for, so enter the bearer token and header values again (or
                            clear them) before saving. An OAuth connection will need to reconnect.
                            {secretMoved && (
                              <>
                                {' '}
                                Enter the OAuth client secret again too, under Manual OAuth
                                configuration.
                              </>
                            )}
                          </Text>
                        )}
                      </FormControl>
                      <FormControl>
                        <FormLabel fontSize="sm">Timeout (seconds)</FormLabel>
                        <NumberInput
                          size="sm"
                          min={1}
                          max={300}
                          value={form.timeout_seconds ?? 30}
                          onChange={(_, val) =>
                            setForm((f) => ({ ...f, timeout_seconds: isNaN(val) ? 30 : val }))
                          }
                        >
                          <NumberInputField />
                          <NumberInputStepper>
                            <NumberIncrementStepper />
                            <NumberDecrementStepper />
                          </NumberInputStepper>
                        </NumberInput>
                      </FormControl>
                      {(() => {
                        const providerID = currentServer?.oauth_provider_id ?? '';
                        const isOAuthManaged =
                          providerID === 'oauth_pkce' ||
                          providerID === 'oauth_client_secret' ||
                          providerID === 'oauth_dcr' ||
                          providerID === 'oauth_metadata';
                        if (isOAuthManaged) return null;
                        const hasStoredToken = !isCreating && !!currentServer?.has_auth_token;
                        return (
                          <Box>
                            <FormControl>
                              <FormLabel fontSize="sm">
                                Bearer Token
                                {hasStoredToken && !hostChanged && !form.clear_auth_token && (
                                  <Text as="span" color="gray.500" ml={1} fontWeight="normal">
                                    (leave blank to keep stored value)
                                  </Text>
                                )}
                              </FormLabel>
                              <Input
                                size="sm"
                                type="password"
                                autoComplete="new-password"
                                placeholder={
                                  hasStoredToken && !form.clear_auth_token
                                    ? hostChanged
                                      ? 'Enter again for the new host'
                                      : '••••••• (unchanged)'
                                    : 'sk-…'
                                }
                                value={form.auth_token ?? ''}
                                isDisabled={!!form.clear_auth_token}
                                onChange={(e) => setForm((f) => ({ ...f, auth_token: e.target.value }))}
                              />
                            </FormControl>
                            {hasStoredToken && (
                              <Checkbox
                                mt={2}
                                size="sm"
                                isChecked={!!form.clear_auth_token}
                                onChange={(e) =>
                                  setForm((f) => ({ ...f, clear_auth_token: e.target.checked, auth_token: '' }))
                                }
                              >
                                Remove stored token
                              </Checkbox>
                            )}
                          </Box>
                        );
                      })()}

                      <FormControl>
                        <FormLabel fontSize="sm">Custom Headers</FormLabel>
                        <Stack spacing={2}>
                          {(form.auth_headers ?? []).map((header, idx) => (
                            <Box key={idx}>
                              <HStack spacing={2}>
                                <Input
                                  size="sm"
                                  placeholder="X-API-KEY"
                                  value={header.name}
                                  onChange={(e) =>
                                    setForm((f) => {
                                      const next = [...(f.auth_headers ?? [])];
                                      next[idx] = { ...next[idx], name: e.target.value };
                                      return { ...f, auth_headers: next };
                                    })
                                  }
                                />
                                <Input
                                  size="sm"
                                  type="password"
                                  autoComplete="new-password"
                                  placeholder={
                                    storedHeaders.has(headerKey(header.name))
                                      ? hostChanged
                                        ? 'Enter again for the new host'
                                        : '••••••• (unchanged)'
                                      : 'value'
                                  }
                                  value={header.value}
                                  onChange={(e) =>
                                    setForm((f) => {
                                      const next = [...(f.auth_headers ?? [])];
                                      next[idx] = { ...next[idx], value: e.target.value };
                                      return { ...f, auth_headers: next };
                                    })
                                  }
                                />
                                <CloseButton
                                  size="sm"
                                  onClick={() =>
                                    setForm((f) => ({
                                      ...f,
                                      auth_headers: (f.auth_headers ?? []).filter((_, i) => i !== idx),
                                    }))
                                  }
                                />
                              </HStack>
                              {isRenamedWithoutValue(header, storedHeaders) && (
                                <Text fontSize="xs" color="orange.600" mt={1}>
                                  The stored value stays with the old header name. Enter the value
                                  again for this name before saving.
                                </Text>
                              )}
                            </Box>
                          ))}
                          <Button
                            size="xs"
                            variant="outline"
                            alignSelf="flex-start"
                            onClick={() =>
                              setForm((f) => ({
                                ...f,
                                auth_headers: [...(f.auth_headers ?? []), { name: '', value: '' } as AuthHeader],
                              }))
                            }
                          >
                            Add header
                          </Button>
                        </Stack>
                      </FormControl>

                      <Box as="details" borderTop="1px solid" borderColor="gray.200" pt={2}>
                        <Box as="summary" cursor="pointer" fontSize="sm" fontWeight="medium">
                          Manual OAuth configuration (advanced)
                        </Box>
                        <Stack mt={2} spacing={2}>
                          <Text fontSize="xs" color="gray.600">
                            Use when the server does not support Dynamic Client Registration.
                            {currentServer?.has_oauth_client_secret && (
                              <> <strong>A client_secret is currently stored.</strong></>
                            )}
                          </Text>
                          <FormControl>
                            <FormLabel fontSize="sm">Client ID</FormLabel>
                            <Input
                              size="sm"
                              placeholder="abcdef1234.5678"
                              value={form.oauth_client_id ?? ''}
                              onChange={(e) => setForm((f) => ({ ...f, oauth_client_id: e.target.value }))}
                            />
                          </FormControl>
                          <FormControl>
                            <FormLabel fontSize="sm">
                              Client Secret
                              {currentServer?.has_oauth_client_secret && !secretMoved && (
                                <Text as="span" color="gray.500" ml={1} fontWeight="normal">
                                  (leave blank to keep stored value)
                                </Text>
                              )}
                            </FormLabel>
                            <Input
                              size="sm"
                              type="password"
                              placeholder={
                                !currentServer?.has_oauth_client_secret
                                  ? ''
                                  : secretMoved
                                    ? 'Enter again for the new host'
                                    : '••••••• (unchanged)'
                              }
                              value={form.oauth_client_secret ?? ''}
                              onChange={(e) => setForm((f) => ({ ...f, oauth_client_secret: e.target.value }))}
                            />
                            {secretMoved && (
                              <Text fontSize="xs" color="orange.600" mt={1}>
                                The host changed. A stored client secret only goes to the host it was
                                saved for, so enter it again before saving.
                              </Text>
                            )}
                          </FormControl>
                          <FormControl>
                            <FormLabel fontSize="sm">Authorize URL</FormLabel>
                            <Input
                              size="sm"
                              placeholder="auto-discovered when blank"
                              value={form.oauth_authorize_url ?? ''}
                              onChange={(e) => setForm((f) => ({ ...f, oauth_authorize_url: e.target.value }))}
                            />
                          </FormControl>
                          <FormControl>
                            <FormLabel fontSize="sm">Token URL</FormLabel>
                            <Input
                              size="sm"
                              placeholder="auto-discovered when blank"
                              value={form.oauth_token_url ?? ''}
                              onChange={(e) => setForm((f) => ({ ...f, oauth_token_url: e.target.value }))}
                            />
                          </FormControl>
                          <FormControl>
                            <Checkbox
                              isChecked={useDefaultScopes}
                              onChange={(e) => {
                                const checked = e.target.checked;
                                setUseDefaultScopes(checked);
                                if (checked) setForm((f) => ({ ...f, oauth_scopes: '' }));
                              }}
                            >
                              <Text fontSize="sm">
                                Use default scopes
                                <Text as="span" color="gray.500" ml={1}>
                                  (whatever the OAuth app declared with the provider)
                                </Text>
                              </Text>
                            </Checkbox>
                          </FormControl>
                          {!useDefaultScopes && (
                            <FormControl>
                              <FormLabel fontSize="sm">Scopes (requested)</FormLabel>
                              <Input
                                size="sm"
                                placeholder="space-separated, e.g. chat:write channels:history"
                                value={form.oauth_scopes ?? ''}
                                onChange={(e) => setForm((f) => ({ ...f, oauth_scopes: e.target.value }))}
                              />
                            </FormControl>
                          )}
                          {currentServer?.oauth_granted_scopes && (
                            <FormControl>
                              <FormLabel fontSize="sm">
                                Granted scopes
                                <Text as="span" color="gray.500" ml={1} fontWeight="normal">
                                  (from latest token exchange)
                                </Text>
                              </FormLabel>
                              <Textarea
                                size="sm"
                                rows={3}
                                isReadOnly
                                fontFamily="mono"
                                fontSize="xs"
                                value={currentServer.oauth_granted_scopes}
                              />
                            </FormControl>
                          )}
                        </Stack>
                      </Box>
                    </>
                  )}

                  {form.mode === 'stdio' && (
                    <>
                      <FormControl>
                        <FormLabel fontSize="sm">Command</FormLabel>
                        <Input
                          size="sm"
                          placeholder="npx"
                          value={form.command ?? ''}
                          onChange={(e) => setForm((f) => ({ ...f, command: e.target.value }))}
                        />
                      </FormControl>
                      <FormControl>
                        <FormLabel fontSize="sm">Args (JSON array)</FormLabel>
                        <Textarea
                          size="sm"
                          fontFamily="mono"
                          fontSize="xs"
                          rows={3}
                          value={argsText}
                          onChange={(e) => setArgsText(e.target.value)}
                          placeholder='["-y", "@modelcontextprotocol/server-filesystem", "/tmp"]'
                        />
                      </FormControl>
                      <FormControl>
                        <FormLabel fontSize="sm">Env (JSON object)</FormLabel>
                        <Textarea
                          size="sm"
                          fontFamily="mono"
                          fontSize="xs"
                          rows={3}
                          value={envText}
                          onChange={(e) => setEnvText(e.target.value)}
                          placeholder='{"MY_VAR": "value"}'
                        />
                        {commandChanged && hasStoredEnv ? (
                          <Text fontSize="xs" color="orange.600" mt={1}>
                            The command or args changed. Stored values only go to the command they
                            were saved for, so enter each value again (or remove it) before saving.
                          </Text>
                        ) : (
                          !isCreating && (
                            <Text fontSize="xs" color="gray.600" mt={1}>
                              Stored values are hidden. Leave a value as "" to keep it.
                            </Text>
                          )
                        )}
                      </FormControl>
                    </>
                  )}

                  <Checkbox
                    isChecked={form.enabled}
                    onChange={(e) => setForm((f) => ({ ...f, enabled: e.target.checked }))}
                  >
                    <Text fontSize="sm">Enabled</Text>
                  </Checkbox>

                  <HStack gap={2} flexWrap="wrap">
                    <Button
                      variant="primary"
                      size="sm"
                      isLoading={createServer.isLoading || updateServer.isLoading}
                      onClick={handleSave}
                    >
                      {isCreating ? 'Create Server' : 'Save'}
                    </Button>
                    {!isCreating && (
                      <>
                        <Button
                          variant="outline"
                          size="sm"
                          isLoading={testServer.isLoading}
                          isDisabled={isBusy}
                          onClick={handleTest}
                        >
                          Test
                        </Button>
                        {(() => {
                          if (!currentServer) return null;
                          if (currentServer.mode !== 'http') return null;
                          if (!currentServer.base_url) return null;
                          const providerID = currentServer.oauth_provider_id ?? '';
                          const isStatic =
                            providerID === 'bearer_token' || providerID === 'custom_headers';
                          if (isStatic) return null;
                          const needsReauth =
                            currentServer.reauth_needed ||
                            currentServer.auth_status === 'missing_credentials' ||
                            currentServer.auth_status === 'invalid' ||
                            currentServer.auth_status === 'reauth_needed';
                          const label = needsReauth ? 'Reconnect' : 'Connect';
                          const title = currentServer.oauth_provider_label
                            ? `${label} via ${currentServer.oauth_provider_label}`
                            : `${label} via OAuth (discovery will run on click)`;
                          return (
                            <Button
                              variant="outline"
                              size="sm"
                              isLoading={startConnect.isLoading || connectPolling}
                              isDisabled={isBusy}
                              onClick={handleConnect}
                              title={title}
                            >
                              {connectPolling ? 'Connecting…' : label}
                            </Button>
                          );
                        })()}
                        <Button
                          variant="outline"
                          size="sm"
                          isLoading={removeServer.isLoading}
                          isDisabled={isBusy}
                          onClick={handleToggleEnabled}
                        >
                          {currentServer?.enabled ? 'Disable' : 'Enable'}
                        </Button>
                        <Button
                          variant="outlineDanger"
                          size="sm"
                          isLoading={removeServer.isLoading}
                          isDisabled={isBusy}
                          onClick={handleDelete}
                        >
                          Delete
                        </Button>
                      </>
                    )}
                    <Button
                      variant="ghost"
                      size="sm"
                      isDisabled={isBusy}
                      onClick={
                        isCreating
                          ? startNew
                          : () => currentServer ? loadServer(currentServer) : undefined
                      }
                    >
                      Reset
                    </Button>
                  </HStack>
                </VStack>
            </Box>
            )
          }
        />
      </Box>
    </Box>
  );
};

export default Servers;
