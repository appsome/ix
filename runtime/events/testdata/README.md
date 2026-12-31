`envelope.json` is the envelope that another implementation of this format produces
for the event of `TestEnvelopeFixture`. Services compare envelopes byte for byte, so
both implementations must keep producing exactly these bytes: change the file only
together with the other implementation.
