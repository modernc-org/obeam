%% Copyright 2026 The obeam Authors. All rights reserved.
%% Use of this source code is governed by a BSD-style
%% license that can be found in the LICENSE file.

%% newer: a module as OTP 28's and OTP 29's erlc write it, for TestNewerOTP:
%% an atom table with the count negated and the lengths in the compact term
%% encoding, one atom of 400 bytes among them, and a literal table that is not
%% compressed. make beam has only OTP 27's erlc, so the .beam files are made
%% by hand, in testdata/otp28 and testdata/otp29:
%%
%%   erlc +deterministic -o otp28 newer.erl     # OTP 28.5.0.9
%%   erlc +deterministic -o otp29 newer.erl     # OTP 29.1.3
-module(newer).
-export([main/0]).

main() ->
    io:format("~w~n~w~n", [long(), lits()]).

%% long is 200 characters of two bytes each, which OTP 27's atom table, a
%% byte for each length, cannot hold.
long() -> 'řřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřřř'.

lits() ->
    [{point, 3, -4}, <<"bytes">>, 2.5, "a string", -123456789012345678901234567890, #{a => 1, b => [x, y]}].
